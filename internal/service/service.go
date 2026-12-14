// Package service - бизнес-логика приложения: команды пользователя и их
// правила (проверка прав доступа, валидация, привязка вопроса к встрече).
// Зависит от абстракций Store и llm.Client, а не от конкретных реализаций.
package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dismoralzor/meeting-notes/internal/llm"
	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/repository"
	"go.uber.org/zap"
)

// Пользовательские ошибки сценариев. Неожиданные (БД, внешние клиенты)
// возвращаются обёрнутыми - их разбор по errors.Is/As.
var (
	// ErrNotReady - материалы встречи ещё не обработаны.
	ErrNotReady = errors.New("встреча ещё не обработана")
	// ErrNotFailed - повторный запуск возможен только для упавшей задачи.
	ErrNotFailed = errors.New("повторный запуск возможен только для неуспешной задачи")
)

// supportedExtensions - допустимые форматы загружаемых файлов: аудио и
// тестовый текстовый файл (для mock speech-клиента).
var supportedExtensions = map[string]bool{
	".mp3": true,
	".wav": true,
	".ogg": true,
	".m4a": true,
	".mp4": true,
	".txt": true,
}

// Store - операции хранения, нужные сервисному слою. Реализация -
// repository.Repository (PostgreSQL); в unit-тестах - подмена.
type Store interface {
	EnsureUser(ctx context.Context, id string) error
	CreateMeetingWithTask(ctx context.Context, userID, title, filePath string) (model.Meeting, model.Task, error)
	Meeting(ctx context.Context, userID string, id int64) (model.Meeting, error)
	TaskByMeeting(ctx context.Context, meetingID int64) (model.Task, error)
	RetryTask(ctx context.Context, meetingID int64) error
	Transcription(ctx context.Context, userID string, meetingID int64) (model.Transcription, error)
	Summary(ctx context.Context, userID string, meetingID int64) (model.Summary, error)
	ListMeetings(ctx context.Context, userID string) ([]model.MeetingListItem, error)
	FindMeetings(ctx context.Context, userID, keyword string) ([]model.MeetingListItem, error)
	DeleteMeeting(ctx context.Context, userID string, id int64) error
	SaveChatMessage(ctx context.Context, meetingID int64, question, answer string) error
}

// Service - команды приложения.
type Service struct {
	store Store
	llm   llm.Client
	log   *zap.Logger
}

// Option - необязательная настройка Service.
type Option func(*Service)

// WithLogger включает структурированное логирование ключевых событий
// (регистрация, загрузка файла, создание задачи, удаление). По умолчанию
// логирование отключено - удобно для тестов.
func WithLogger(log *zap.Logger) Option {
	return func(s *Service) { s.log = log }
}

// New собирает сервис на заданном хранилище и LLM-клиенте.
func New(store Store, llmClient llm.Client, opts ...Option) *Service {
	s := &Service{store: store, llm: llmClient, log: zap.NewNop()}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Register регистрирует пользователя (идемпотентно - повторный вызов не
// ошибка), команда start.
func (s *Service) Register(ctx context.Context, userID string) error {
	if strings.TrimSpace(userID) == "" {
		return errors.New("пустой идентификатор пользователя")
	}
	if err := s.store.EnsureUser(ctx, userID); err != nil {
		s.log.Error("register user", zap.String("user_id", userID), zap.Error(err))
		return err
	}
	s.log.Info("user registered", zap.String("user_id", userID))
	return nil
}

// Load - команда load <path>: проверяет файл, создаёт встречу и задачу
// обработки (одна транзакция внутри хранилища). Сама обработка - асинхронно,
// воркер подбирает задачи в статусе created сам.
func (s *Service) Load(ctx context.Context, userID, path string) (model.Meeting, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return model.Meeting{}, errors.New("укажите путь к файлу: load <path>")
	}

	if !supportedExtensions[strings.ToLower(filepath.Ext(path))] {
		return model.Meeting{}, fmt.Errorf("формат файла не поддерживается: %s", filepath.Ext(path))
	}

	if _, err := os.Stat(path); err != nil {
		return model.Meeting{}, fmt.Errorf("файл не найден: %s", path)
	}

	if err := s.store.EnsureUser(ctx, userID); err != nil {
		return model.Meeting{}, err
	}

	title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	meeting, _, err := s.store.CreateMeetingWithTask(ctx, userID, title, path)
	if err != nil {
		s.log.Error("create meeting with task", zap.String("user_id", userID), zap.Error(err))
		return model.Meeting{}, err
	}
	s.log.Info("file loaded, task queued",
		zap.String("user_id", userID), zap.Int64("meeting_id", meeting.ID), zap.String("title", title))
	return meeting, nil
}

// List - команда list: встречи пользователя со статусами и выжимками.
func (s *Service) List(ctx context.Context, userID string) ([]model.MeetingListItem, error) {
	return s.store.ListMeetings(ctx, userID)
}

// Status - команда status <id>: текущий статус обработки своей встречи.
func (s *Service) Status(ctx context.Context, userID string, id int64) (model.Meeting, model.Task, error) {
	meeting, err := s.store.Meeting(ctx, userID, id)
	if err != nil {
		return model.Meeting{}, model.Task{}, err
	}
	task, err := s.store.TaskByMeeting(ctx, id)
	if err != nil {
		return model.Meeting{}, model.Task{}, err
	}
	return meeting, task, nil
}

// Get - команда get <id>: полная транскрипция своей встречи.
func (s *Service) Get(ctx context.Context, userID string, id int64) (model.Transcription, error) {
	if _, err := s.store.Meeting(ctx, userID, id); err != nil {
		return model.Transcription{}, err
	}
	tr, err := s.store.Transcription(ctx, userID, id)
	if errors.Is(err, repository.ErrNotFound) {
		return model.Transcription{}, ErrNotReady
	}
	if err != nil {
		return model.Transcription{}, err
	}
	return tr, nil
}

// GetSummary - выжимка своей встречи. Готова, когда обработка дошла до
// статуса summarized; get показывает её после транскрипции, если есть.
func (s *Service) GetSummary(ctx context.Context, userID string, id int64) (model.Summary, error) {
	if _, err := s.store.Meeting(ctx, userID, id); err != nil {
		return model.Summary{}, err
	}
	sm, err := s.store.Summary(ctx, userID, id)
	if errors.Is(err, repository.ErrNotFound) {
		return model.Summary{}, ErrNotReady
	}
	if err != nil {
		return model.Summary{}, err
	}
	return sm, nil
}

// Find - команда find <keyword>: поиск по транскрипциям и выжимкам только
// среди своих встреч (фильтр user_id - в запросе хранилища).
func (s *Service) Find(ctx context.Context, userID, keyword string) ([]model.MeetingListItem, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, errors.New("укажите ключевое слово: find <keyword>")
	}
	return s.store.FindMeetings(ctx, userID, keyword)
}

// Chat - команда chat <id> <text>: вопрос к LLM по материалам встречи.
// Привязка вопроса к встрече - по идентификатору; контекстом для LLM служат
// транскрипция и выжимка. Пара "вопрос-ответ" сохраняется в историю.
func (s *Service) Chat(ctx context.Context, userID string, id int64, question string) (string, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return "", errors.New("укажите текст вопроса: chat <id> <text>")
	}

	if _, err := s.store.Meeting(ctx, userID, id); err != nil {
		return "", err
	}

	tr, err := s.store.Transcription(ctx, userID, id)
	if errors.Is(err, repository.ErrNotFound) {
		return "", ErrNotReady
	}
	if err != nil {
		return "", err
	}

	// Выжимка опциональна: транскрипция готова раньше, вопрос задавать уже
	// можно.
	contextText := tr.Text
	if summary, err := s.store.Summary(ctx, userID, id); err == nil {
		contextText = summary.Text + "\n\n" + tr.Text
	}

	answer, err := s.llm.Chat(ctx, contextText, question)
	if err != nil {
		return "", fmt.Errorf("llm: %w", err)
	}

	if err := s.store.SaveChatMessage(ctx, id, question, answer); err != nil {
		return "", err
	}
	return answer, nil
}

// Retry - команда retry <id>: повторный запуск обработки упавшей задачи.
// Задача возвращается в created, воркер подберёт её сам; успешные встречи
// повторно не запускаем.
func (s *Service) Retry(ctx context.Context, userID string, id int64) error {
	if _, err := s.store.Meeting(ctx, userID, id); err != nil {
		return err
	}
	if err := s.store.RetryTask(ctx, id); err != nil {
		if errors.Is(err, repository.ErrNotFailed) {
			return ErrNotFailed
		}
		return err
	}
	s.log.Info("task retried", zap.String("user_id", userID), zap.Int64("meeting_id", id))
	return nil
}

// Delete - команда delete <id>: удаление встречи со всеми связанными
// данными (каскад в БД: задача, транскрипция, выжимка, история чата).
func (s *Service) Delete(ctx context.Context, userID string, id int64) error {
	if err := s.store.DeleteMeeting(ctx, userID, id); err != nil {
		return err
	}
	s.log.Info("meeting deleted", zap.String("user_id", userID), zap.Int64("meeting_id", id))
	return nil
}
