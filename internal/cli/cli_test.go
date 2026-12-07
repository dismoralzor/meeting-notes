package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/repository"
	"github.com/dismoralzor/meeting-notes/internal/service"
)

// storeStub - минимальная in-memory реализация service.Store для тестов CLI.
type storeStub struct {
	meetings       map[int64]model.Meeting
	tasks          map[int64]model.Task
	transcriptions map[int64]model.Transcription
	nextID         int64
}

func newStoreStub() *storeStub {
	return &storeStub{
		meetings:       map[int64]model.Meeting{},
		tasks:          map[int64]model.Task{},
		transcriptions: map[int64]model.Transcription{},
		nextID:         1,
	}
}

func (s *storeStub) EnsureUser(context.Context, string) error { return nil }

func (s *storeStub) CreateMeetingWithTask(_ context.Context, userID, title, filePath string) (model.Meeting, model.Task, error) {
	m := model.Meeting{ID: s.nextID, UserID: userID, Title: title, FilePath: filePath}
	t := model.Task{ID: s.nextID, MeetingID: s.nextID, Status: model.StatusCreated}
	s.meetings[m.ID] = m
	s.tasks[m.ID] = t
	s.nextID++
	return m, t, nil
}

func (s *storeStub) Meeting(_ context.Context, userID string, id int64) (model.Meeting, error) {
	m, ok := s.meetings[id]
	if !ok || m.UserID != userID {
		return model.Meeting{}, errNotFoundStub
	}
	return m, nil
}

func (s *storeStub) TaskByMeeting(_ context.Context, meetingID int64) (model.Task, error) {
	return s.tasks[meetingID], nil
}

func (s *storeStub) RetryTask(context.Context, int64) error { return nil }

func (s *storeStub) Transcription(_ context.Context, _ string, meetingID int64) (model.Transcription, error) {
	tr, ok := s.transcriptions[meetingID]
	if !ok {
		return model.Transcription{}, errNotFoundStub
	}
	return tr, nil
}

func (s *storeStub) Summary(_ context.Context, _ string, meetingID int64) (model.Summary, error) {
	return model.Summary{}, errNotFoundStub
}

func (s *storeStub) ListMeetings(_ context.Context, userID string) ([]model.MeetingListItem, error) {
	var out []model.MeetingListItem
	for _, m := range s.meetings {
		if m.UserID == userID {
			out = append(out, model.MeetingListItem{Meeting: m, Status: s.tasks[m.ID].Status})
		}
	}
	return out, nil
}

func (s *storeStub) FindMeetings(_ context.Context, userID, keyword string) ([]model.MeetingListItem, error) {
	var out []model.MeetingListItem
	for _, m := range s.meetings {
		tr, ok := s.transcriptions[m.ID]
		if m.UserID == userID && ok && strings.Contains(tr.Text, keyword) {
			out = append(out, model.MeetingListItem{Meeting: m, Status: s.tasks[m.ID].Status})
		}
	}
	return out, nil
}

func (s *storeStub) DeleteMeeting(_ context.Context, userID string, id int64) error {
	delete(s.meetings, id)
	return nil
}

func (s *storeStub) SaveChatMessage(context.Context, int64, string, string) error { return nil }

// errNotFoundStub - сервис сравнивает через errors.Is с repository.ErrNotFound,
// поэтому стаб использует её саму.
var errNotFoundStub = repository.ErrNotFound

// fakeLLMStub - подмена LLM-клиента.
type fakeLLMStub struct{}

func (fakeLLMStub) Summarize(_ context.Context, transcription string) (string, error) {
	return transcription, nil
}

func (fakeLLMStub) Chat(_ context.Context, _, _ string) (string, error) {
	return "ответ", nil
}

func newTestApp(svc *service.Service) (*App, *bytes.Buffer) {
	out := &bytes.Buffer{}
	return New(svc, "u1", out), out
}

func TestCLI_LoadListStatus(t *testing.T) {
	svc := service.New(newStoreStub(), fakeLLMStub{})
	app, out := newTestApp(svc)

	testFile := filepath.Join(t.TempDir(), "meet.txt")
	if err := os.WriteFile(testFile, []byte("текст встречи"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := app.executeLine(ctx, "load "+testFile); err != nil {
		t.Fatalf("load: %v", err)
	}
	if !strings.Contains(out.String(), "id=1") {
		t.Fatalf("ожидался id=1 в выводе: %q", out.String())
	}

	out.Reset()
	if _, err := app.executeLine(ctx, "list"); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out.String(), "id=1") || !strings.Contains(out.String(), "created") {
		t.Fatalf("вывод list: %q", out.String())
	}

	out.Reset()
	if _, err := app.executeLine(ctx, "status 1"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(out.String(), "статус=created") {
		t.Fatalf("вывод status: %q", out.String())
	}
}

func TestCLI_Errors(t *testing.T) {
	svc := service.New(newStoreStub(), fakeLLMStub{})
	app, _ := newTestApp(svc)
	ctx := context.Background()

	tests := []string{
		"unknowncmd", // неизвестная команда
		"status",     // без обязательного аргумента
		"status abc", // нечисловой id
		"load",       // без пути
		"chat 1",     // без текста вопроса
		"get 99",     // несуществующая встреча
		"find",       // без ключевого слова
		"retry 99",   // несуществующая встреча
		"delete abc", // нечисловой id
	}
	for _, line := range tests {
		t.Run(line, func(t *testing.T) {
			if _, err := app.executeLine(ctx, line); err == nil {
				t.Fatalf("команда %q должна вернуть ошибку", line)
			}
		})
	}
}

func TestCLI_ExitCommand(t *testing.T) {
	svc := service.New(newStoreStub(), fakeLLMStub{})
	app, _ := newTestApp(svc)

	quit, err := app.executeLine(context.Background(), "exit")
	if err != nil {
		t.Fatalf("exit: %v", err)
	}
	if !quit {
		t.Fatal("exit должна завершать сессию")
	}
}
