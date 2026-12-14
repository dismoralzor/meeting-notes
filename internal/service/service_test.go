package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/repository"
)

// fakeStore - подмена хранилища для unit-тестов сервисного слоя; логика
// разграничения по user_id повторяет SQL-запросы репозитория.
type fakeStore struct {
	users          map[string]bool
	meetings       map[int64]model.Meeting
	tasks          map[int64]model.Task
	transcriptions map[int64]model.Transcription
	summaries      map[int64]model.Summary
	chats          []chatRecord
	nextID         int64
}

type chatRecord struct {
	meetingID int64
	question  string
	answer    string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		users:          map[string]bool{},
		meetings:       map[int64]model.Meeting{},
		tasks:          map[int64]model.Task{},
		transcriptions: map[int64]model.Transcription{},
		summaries:      map[int64]model.Summary{},
		nextID:         1,
	}
}

func (f *fakeStore) EnsureUser(_ context.Context, id string) error {
	f.users[id] = true
	return nil
}

func (f *fakeStore) CreateMeetingWithTask(_ context.Context, userID, title, filePath string) (model.Meeting, model.Task, error) {
	m := model.Meeting{ID: f.nextID, UserID: userID, Title: title, FilePath: filePath}
	f.meetings[m.ID] = m
	t := model.Task{ID: m.ID, MeetingID: m.ID, Status: model.StatusCreated}
	f.tasks[m.ID] = t
	f.nextID++
	return m, t, nil
}

func (f *fakeStore) Meeting(_ context.Context, userID string, id int64) (model.Meeting, error) {
	m, ok := f.meetings[id]
	if !ok || m.UserID != userID {
		return model.Meeting{}, repository.ErrNotFound
	}
	return m, nil
}

func (f *fakeStore) TaskByMeeting(_ context.Context, meetingID int64) (model.Task, error) {
	t, ok := f.tasks[meetingID]
	if !ok {
		return model.Task{}, repository.ErrNotFound
	}
	return t, nil
}

func (f *fakeStore) RetryTask(_ context.Context, meetingID int64) error {
	t, ok := f.tasks[meetingID]
	if !ok || t.Status != model.StatusFailed {
		return repository.ErrNotFailed
	}
	t.Status = model.StatusCreated
	t.Error = ""
	f.tasks[meetingID] = t
	return nil
}

func (f *fakeStore) Transcription(_ context.Context, userID string, meetingID int64) (model.Transcription, error) {
	if _, err := f.Meeting(context.Background(), userID, meetingID); err != nil {
		return model.Transcription{}, err
	}
	tr, ok := f.transcriptions[meetingID]
	if !ok {
		return model.Transcription{}, repository.ErrNotFound
	}
	return tr, nil
}

func (f *fakeStore) Summary(_ context.Context, userID string, meetingID int64) (model.Summary, error) {
	if _, err := f.Meeting(context.Background(), userID, meetingID); err != nil {
		return model.Summary{}, err
	}
	s, ok := f.summaries[meetingID]
	if !ok {
		return model.Summary{}, repository.ErrNotFound
	}
	return s, nil
}

func (f *fakeStore) ListMeetings(_ context.Context, userID string) ([]model.MeetingListItem, error) {
	var out []model.MeetingListItem
	for _, m := range f.meetings {
		if m.UserID != userID {
			continue
		}
		item := model.MeetingListItem{Meeting: m, Status: f.tasks[m.ID].Status}
		if s, ok := f.summaries[m.ID]; ok {
			item.Summary = s.Text
		}
		out = append(out, item)
	}
	return out, nil
}

func (f *fakeStore) FindMeetings(_ context.Context, userID, keyword string) ([]model.MeetingListItem, error) {
	var out []model.MeetingListItem
	for _, m := range f.meetings {
		if m.UserID != userID {
			continue
		}
		var hay string
		if tr, ok := f.transcriptions[m.ID]; ok {
			hay += tr.Text
		}
		if s, ok := f.summaries[m.ID]; ok {
			hay += s.Text
		}
		if contains(hay, keyword) {
			item := model.MeetingListItem{Meeting: m, Status: f.tasks[m.ID].Status}
			out = append(out, item)
		}
	}
	return out, nil
}

func (f *fakeStore) DeleteMeeting(_ context.Context, userID string, id int64) error {
	m, ok := f.meetings[id]
	if !ok || m.UserID != userID {
		return repository.ErrNotFound
	}
	delete(f.meetings, id)
	delete(f.tasks, id)
	delete(f.transcriptions, id)
	delete(f.summaries, id)
	return nil
}

func (f *fakeStore) SaveChatMessage(_ context.Context, meetingID int64, question, answer string) error {
	f.chats = append(f.chats, chatRecord{meetingID: meetingID, question: question, answer: answer})
	return nil
}

func contains(hay, needle string) bool {
	if needle == "" {
		return true
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		if hay[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// fakeLLM - подмена LLM-клиента.
type fakeLLM struct {
	summary string
	answer  string
	err     error
}

func (f fakeLLM) Summarize(_ context.Context, transcription string) (string, error) {
	return f.summary, f.err
}

func (f fakeLLM) Chat(_ context.Context, _, question string) (string, error) {
	return f.answer, f.err
}

func TestRegister(t *testing.T) {
	svc := New(newFakeStore(), fakeLLM{})

	if err := svc.Register(context.Background(), ""); err == nil {
		t.Fatal("пустой user_id должен быть ошибкой")
	}
	if err := svc.Register(context.Background(), "u1"); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

func TestLoad(t *testing.T) {
	svc := New(newFakeStore(), fakeLLM{})
	testFile := filepath.Join(t.TempDir(), "meet.txt")
	if err := os.WriteFile(testFile, []byte("текст встречи"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("пустой путь", func(t *testing.T) {
		if _, err := svc.Load(context.Background(), "u1", "  "); err == nil {
			t.Fatal("ожидалась ошибка")
		}
	})

	t.Run("неподдерживаемый формат", func(t *testing.T) {
		if _, err := svc.Load(context.Background(), "u1", testFile+".exe"); err == nil {
			t.Fatal("ожидалась ошибка формата")
		}
	})

	t.Run("файл не найден", func(t *testing.T) {
		if _, err := svc.Load(context.Background(), "u1", testFile+".nope"); err == nil {
			t.Fatal("ожидалась ошибка: файл не найден")
		}
	})

	t.Run("успешная загрузка создаёт встречу и задачу", func(t *testing.T) {
		meeting, err := svc.Load(context.Background(), "u1", testFile)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if meeting.Title != "meet" {
			t.Errorf("Title = %q, want meet", meeting.Title)
		}
		_, task, err := svc.Status(context.Background(), "u1", meeting.ID)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if task.Status != model.StatusCreated {
			t.Errorf("Status = %q, want created", task.Status)
		}
	})
}

func TestGet_NotReadyAndForeign(t *testing.T) {
	store := newFakeStore()
	svc := New(store, fakeLLM{})
	m, task, _ := store.CreateMeetingWithTask(context.Background(), "u1", "t", "f")
	_ = task

	// Встреча есть, транскрипции ещё нет - ErrNotReady.
	if _, err := svc.Get(context.Background(), "u1", m.ID); !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v, want ErrNotReady", err)
	}

	// Чужая встреча - ErrNotFound, не раскрываем её существование.
	if _, err := svc.Get(context.Background(), "u2", m.ID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestGetSummary(t *testing.T) {
	store := newFakeStore()
	svc := New(store, fakeLLM{})
	m, _, _ := store.CreateMeetingWithTask(context.Background(), "u1", "t", "f")

	// Выжимки ещё нет - ErrNotReady.
	if _, err := svc.GetSummary(context.Background(), "u1", m.ID); !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v, want ErrNotReady", err)
	}

	// Чужая встреча - ErrNotFound.
	if _, err := svc.GetSummary(context.Background(), "u2", m.ID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}

	store.summaries[m.ID] = model.Summary{MeetingID: m.ID, Text: "выжимка"}
	sm, err := svc.GetSummary(context.Background(), "u1", m.ID)
	if err != nil {
		t.Fatalf("GetSummary: %v", err)
	}
	if sm.Text != "выжимка" {
		t.Errorf("Text = %q, want выжимка", sm.Text)
	}
}

func TestFind_OnlyOwnMeetings(t *testing.T) {
	store := newFakeStore()
	svc := New(store, fakeLLM{})
	m1, _, _ := store.CreateMeetingWithTask(context.Background(), "u1", "mine", "f")
	m2, _, _ := store.CreateMeetingWithTask(context.Background(), "u2", "theirs", "f")
	store.transcriptions[m1.ID] = model.Transcription{MeetingID: m1.ID, Text: "договорились о сроках"}
	store.transcriptions[m2.ID] = model.Transcription{MeetingID: m2.ID, Text: "договорились о бюджете"}

	items, err := svc.Find(context.Background(), "u1", "договорились")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(items) != 1 || items[0].Meeting.ID != m1.ID {
		t.Fatalf("найдено %v встреч, want только свою: %+v", len(items), items)
	}

	if _, err := svc.Find(context.Background(), "u1", "  "); err == nil {
		t.Fatal("пустой keyword должен быть ошибкой")
	}
}

func TestChat(t *testing.T) {
	store := newFakeStore()
	svc := New(store, fakeLLM{answer: "ответ"})
	m, _, _ := store.CreateMeetingWithTask(context.Background(), "u1", "t", "f")

	t.Run("вопрос без материалов - ErrNotReady", func(t *testing.T) {
		if _, err := svc.Chat(context.Background(), "u1", m.ID, "что решили?"); !errors.Is(err, ErrNotReady) {
			t.Fatalf("err = %v, want ErrNotReady", err)
		}
	})

	t.Run("ответ сохраняется в историю", func(t *testing.T) {
		store.transcriptions[m.ID] = model.Transcription{MeetingID: m.ID, Text: "текст"}
		store.summaries[m.ID] = model.Summary{MeetingID: m.ID, Text: "выжимка"}

		answer, err := svc.Chat(context.Background(), "u1", m.ID, "что решили?")
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if answer != "ответ" {
			t.Errorf("answer = %q, want ответ", answer)
		}
		if len(store.chats) != 1 || store.chats[0].question != "что решили?" {
			t.Errorf("история чата не сохранилась: %+v", store.chats)
		}
	})

	t.Run("пустой вопрос", func(t *testing.T) {
		if _, err := svc.Chat(context.Background(), "u1", m.ID, " "); err == nil {
			t.Fatal("ожидалась ошибка")
		}
	})
}

func TestRetry(t *testing.T) {
	store := newFakeStore()
	svc := New(store, fakeLLM{})
	m, _, _ := store.CreateMeetingWithTask(context.Background(), "u1", "t", "f")

	// Задача не failed - повторный запуск запрещён.
	if err := svc.Retry(context.Background(), "u1", m.ID); !errors.Is(err, ErrNotFailed) {
		t.Fatalf("err = %v, want ErrNotFailed", err)
	}

	store.tasks[m.ID] = model.Task{MeetingID: m.ID, Status: model.StatusFailed, Error: "boom"}
	if err := svc.Retry(context.Background(), "u1", m.ID); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if store.tasks[m.ID].Status != model.StatusCreated {
		t.Errorf("Status = %q, want created", store.tasks[m.ID].Status)
	}

	// Чужая встреча не ретраится.
	if err := svc.Retry(context.Background(), "u2", m.ID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestDelete(t *testing.T) {
	store := newFakeStore()
	svc := New(store, fakeLLM{})
	m, _, _ := store.CreateMeetingWithTask(context.Background(), "u1", "t", "f")

	if err := svc.Delete(context.Background(), "u2", m.ID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("чужая встреча: err = %v, want ErrNotFound", err)
	}

	if err := svc.Delete(context.Background(), "u1", m.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := store.meetings[m.ID]; ok {
		t.Fatal("встреча не удалена")
	}
}
