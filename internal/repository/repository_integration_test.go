package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/dismoralzor/meeting-notes/internal/model"
)

// testDB поднимает изолированную временную базу под каждый тест: создаёт её
// на сервере из TEST_DATABASE_DSN и удаляет по завершении. Данные демо-базы
// тесты не трогают никогда. Без переменной тесты пропускаются: локально они
// поднимаются вручную, в CI - через сервисный контейнер.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("TEST_DATABASE_DSN не задан - пропуск интеграционного теста")
	}
	return newTempDB(t, dsn)
}

// newTempDB создаёт временную базу с уникальным именем и накатывает миграции.
// DSN указывает на служебную базу (например, postgres) того же сервера.
func newTempDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	t.Cleanup(func() { admin.Close() })

	name := fmt.Sprintf("meeting_notes_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatalf("create temp db: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("drop temp db: %v", err)
		}
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatalf("open temp db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := RunMigrations(db); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return db
}

func TestRepository_FullFlow(t *testing.T) {
	repo := New(testDB(t))
	ctx := context.Background()

	// Регистрация идемпотентна.
	if err := repo.EnsureUser(ctx, "u1"); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	if err := repo.EnsureUser(ctx, "u1"); err != nil {
		t.Fatalf("EnsureUser повторно: %v", err)
	}
	if err := repo.EnsureUser(ctx, "u2"); err != nil {
		t.Fatalf("EnsureUser u2: %v", err)
	}

	// Встреча + задача одной операцией.
	m, task, err := repo.CreateMeetingWithTask(ctx, "u1", "планёрка", "meet.mp3")
	if err != nil {
		t.Fatalf("CreateMeetingWithTask: %v", err)
	}
	if task.Status != model.StatusCreated {
		t.Errorf("Status = %q, want created", task.Status)
	}

	// Конвейер статусов.
	if err := repo.SetTaskStatus(ctx, m.ID, model.StatusProcessing); err != nil {
		t.Fatalf("SetTaskStatus: %v", err)
	}
	if err := repo.SaveTranscription(ctx, m.ID, "договорились о сроках"); err != nil {
		t.Fatalf("SaveTranscription: %v", err)
	}
	if err := repo.SaveSummary(ctx, m.ID, "выжимка"); err != nil {
		t.Fatalf("SaveSummary: %v", err)
	}
	if err := repo.SetTaskStatus(ctx, m.ID, model.StatusCompleted); err != nil {
		t.Fatalf("SetTaskStatus completed: %v", err)
	}

	gotTask, err := repo.TaskByMeeting(ctx, m.ID)
	if err != nil {
		t.Fatalf("TaskByMeeting: %v", err)
	}
	if gotTask.Status != model.StatusCompleted {
		t.Errorf("Status = %q, want completed", gotTask.Status)
	}

	// get: транскрипция своей встречи.
	tr, err := repo.Transcription(ctx, "u1", m.ID)
	if err != nil {
		t.Fatalf("Transcription: %v", err)
	}
	if tr.Text != "договорились о сроках" {
		t.Errorf("Text = %q", tr.Text)
	}

	// list: встреча со статусом и выжимкой.
	items, err := repo.ListMeetings(ctx, "u1")
	if err != nil {
		t.Fatalf("ListMeetings: %v", err)
	}
	if len(items) != 1 || items[0].Status != model.StatusCompleted || items[0].Summary != "выжимка" {
		t.Errorf("ListMeetings = %+v", items)
	}

	// find: поиск только по своим встречам.
	found, err := repo.FindMeetings(ctx, "u1", "сроках")
	if err != nil {
		t.Fatalf("FindMeetings: %v", err)
	}
	if len(found) != 1 || found[0].Meeting.ID != m.ID {
		t.Errorf("FindMeetings = %+v", found)
	}
	if found[0].Snippet == "" {
		t.Error("Snippet пуст")
	}
	found, err = repo.FindMeetings(ctx, "u2", "сроках")
	if err != nil {
		t.Fatalf("FindMeetings u2: %v", err)
	}
	if len(found) != 0 {
		t.Errorf("u2 видит чужие встречи: %+v", found)
	}

	// Разграничение: чужая встреча не отдаётся и не удаляется.
	if _, err := repo.Meeting(ctx, "u2", m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Meeting чужой: err = %v, want ErrNotFound", err)
	}
	if err := repo.DeleteMeeting(ctx, "u2", m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteMeeting чужой: err = %v, want ErrNotFound", err)
	}

	// История чата.
	if err := repo.SaveChatMessage(ctx, m.ID, "вопрос", "ответ"); err != nil {
		t.Fatalf("SaveChatMessage: %v", err)
	}
	history, err := repo.ChatHistory(ctx, "u1", m.ID)
	if err != nil {
		t.Fatalf("ChatHistory: %v", err)
	}
	if len(history) != 1 || history[0].Question != "вопрос" {
		t.Errorf("ChatHistory = %+v", history)
	}

	// Удаление каскадом.
	if err := repo.DeleteMeeting(ctx, "u1", m.ID); err != nil {
		t.Fatalf("DeleteMeeting: %v", err)
	}
	if _, err := repo.Transcription(ctx, "u1", m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("транскрипция после delete: err = %v, want ErrNotFound", err)
	}
}

func TestRepository_RetryOnlyFailed(t *testing.T) {
	repo := New(testDB(t))
	ctx := context.Background()

	if err := repo.EnsureUser(ctx, "u1"); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	m, _, err := repo.CreateMeetingWithTask(ctx, "u1", "встреча", "a.mp3")
	if err != nil {
		t.Fatalf("CreateMeetingWithTask: %v", err)
	}

	// Не failed - повторный запуск запрещён.
	if err := repo.RetryTask(ctx, m.ID); !errors.Is(err, ErrNotFailed) {
		t.Errorf("RetryTask created: err = %v, want ErrNotFailed", err)
	}

	// failed -> created с очисткой ошибки.
	if err := repo.FailTask(ctx, m.ID, "boom"); err != nil {
		t.Fatalf("FailTask: %v", err)
	}
	if err := repo.RetryTask(ctx, m.ID); err != nil {
		t.Fatalf("RetryTask failed: %v", err)
	}
	task, err := repo.TaskByMeeting(ctx, m.ID)
	if err != nil {
		t.Fatalf("TaskByMeeting: %v", err)
	}
	if task.Status != model.StatusCreated || task.Error != "" {
		t.Errorf("после retry: status=%q error=%q, want created и пустую ошибку", task.Status, task.Error)
	}
}

func TestRepository_TasksInStatus(t *testing.T) {
	repo := New(testDB(t))
	ctx := context.Background()

	if err := repo.EnsureUser(ctx, "u1"); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	m1, _, _ := repo.CreateMeetingWithTask(ctx, "u1", "a", "a.mp3")
	m2, _, _ := repo.CreateMeetingWithTask(ctx, "u1", "b", "b.mp3")

	tasks, err := repo.TasksInStatus(ctx, model.StatusCreated)
	if err != nil {
		t.Fatalf("TasksInStatus: %v", err)
	}
	if len(tasks) != 2 {
		t.Errorf("created задач = %d, want 2", len(tasks))
	}

	if err := repo.SetTaskStatus(ctx, m1.ID, model.StatusCompleted); err != nil {
		t.Fatalf("SetTaskStatus: %v", err)
	}
	tasks, err = repo.TasksInStatus(ctx, model.StatusCreated)
	if err != nil {
		t.Fatalf("TasksInStatus: %v", err)
	}
	if len(tasks) != 1 || tasks[0].MeetingID != m2.ID {
		t.Errorf("после завершения m1: %+v", tasks)
	}
}

func TestRepository_ClaimTask(t *testing.T) {
	repo := New(testDB(t))
	ctx := context.Background()

	if err := repo.EnsureUser(ctx, "u1"); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	m, _, err := repo.CreateMeetingWithTask(ctx, "u1", "встреча", "a.mp3")
	if err != nil {
		t.Fatalf("CreateMeetingWithTask: %v", err)
	}

	// Первый захват из created.
	prev, err := repo.ClaimTask(ctx, m.ID)
	if err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if prev != model.StatusCreated {
		t.Errorf("prev = %q, want created", prev)
	}

	// Повторный захват из processing невозможен - второй процесс не заберёт задачу.
	if _, err := repo.ClaimTask(ctx, m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("повторный ClaimTask: err = %v, want ErrNotFound", err)
	}

	// Захват со промежуточной стадии сообщает, откуда продолжать конвейер.
	if err := repo.SetTaskStatus(ctx, m.ID, model.StatusTranscribed); err != nil {
		t.Fatalf("SetTaskStatus: %v", err)
	}
	prev, err = repo.ClaimTask(ctx, m.ID)
	if err != nil {
		t.Fatalf("ClaimTask transcribed: %v", err)
	}
	if prev != model.StatusTranscribed {
		t.Errorf("prev = %q, want transcribed", prev)
	}
}
