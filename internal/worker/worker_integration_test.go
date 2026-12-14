package worker

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/repository"
)

// testDB поднимает изолированную временную базу под тест (как в пакете
// repository): демо-данные тесты не трогают. Без TEST_DATABASE_DSN - пропуск.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("TEST_DATABASE_DSN не задан - пропуск интеграционного теста")
	}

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

	if err := repository.RunMigrations(db); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return db
}

// Два пула над общей БД (модель двух экземпляров приложения): задачу
// обрабатывает ровно один из них, speech-клиент вызывается один раз.
func TestPool_TwoPoolsSingleClaim(t *testing.T) {
	repo := repository.New(testDB(t))
	ctx := context.Background()

	if err := repo.EnsureUser(ctx, "u1"); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}

	// Общий speech-клиент со счётчиком: дубль обработки был бы виден по нему.
	sp := &fakeSpeech{delay: 200 * time.Millisecond}
	newPool := func() *Pool {
		p := New(repo, sp, &fakeLLM{}, zap.NewNop(), 1, 30*time.Second, 30*time.Second)
		p.pollInterval = 20 * time.Millisecond
		return p
	}

	poolCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	go func() { newPool().Run(poolCtx); done <- struct{}{} }()
	go func() { newPool().Run(poolCtx); done <- struct{}{} }()

	// Восстановление сирот на старте обоих пулов должно завершиться до
	// появления задачи: оно рассчитано на задачи прошлого процесса.
	time.Sleep(100 * time.Millisecond)

	m, _, err := repo.CreateMeetingWithTask(ctx, "u1", "планёрка", "meet.mp3")
	if err != nil {
		t.Fatalf("CreateMeetingWithTask: %v", err)
	}

	waitRepoStatus(t, repo, m.ID, model.StatusCompleted, 10*time.Second)

	if got := sp.calls.Load(); got != 1 {
		t.Errorf("speech-клиент вызван %d раз при двух пулах, want 1", got)
	}

	cancel()
	<-done
	<-done
}

// Перезапуск после аварии: задача, застрявшая в processing, возвращается в
// очередь и обрабатывается заново; задачи со стадий transcribed/summarized
// продолжаются с места остановки без повторных вызовов провайдеров.
func TestPool_RecoversAfterCrash(t *testing.T) {
	repo := repository.New(testDB(t))
	ctx := context.Background()

	if err := repo.EnsureUser(ctx, "u1"); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}

	// Упали во время транскрипции: ответа провайдера в БД нет.
	m1, _, err := repo.CreateMeetingWithTask(ctx, "u1", "a", "a.mp3")
	if err != nil {
		t.Fatalf("CreateMeetingWithTask: %v", err)
	}
	if err := repo.SetTaskStatus(ctx, m1.ID, model.StatusProcessing); err != nil {
		t.Fatalf("SetTaskStatus: %v", err)
	}

	// Упали после сохранения транскрипции.
	m2, _, err := repo.CreateMeetingWithTask(ctx, "u1", "b", "b.mp3")
	if err != nil {
		t.Fatalf("CreateMeetingWithTask: %v", err)
	}
	if err := repo.SaveTranscription(ctx, m2.ID, "готовая транскрипция"); err != nil {
		t.Fatalf("SaveTranscription: %v", err)
	}

	// Упали после сохранения выжимки.
	m3, _, err := repo.CreateMeetingWithTask(ctx, "u1", "c", "c.mp3")
	if err != nil {
		t.Fatalf("CreateMeetingWithTask: %v", err)
	}
	if err := repo.SaveSummary(ctx, m3.ID, "готовая выжимка"); err != nil {
		t.Fatalf("SaveSummary: %v", err)
	}

	sp := &fakeSpeech{}
	lm := &fakeLLM{}
	pool := New(repo, sp, lm, zap.NewNop(), 3, 30*time.Second, 30*time.Second)
	pool.pollInterval = 20 * time.Millisecond

	poolCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { pool.Run(poolCtx); close(done) }()

	for _, id := range []int64{m1.ID, m2.ID, m3.ID} {
		waitRepoStatus(t, repo, id, model.StatusCompleted, 10*time.Second)
	}

	// Транскрипция вызывается только для задачи без сохранённого текста.
	if got := sp.calls.Load(); got != 1 {
		t.Errorf("speech-клиент вызван %d раз, want 1 (только сирота из processing)", got)
	}
	// Выжимка - для сироты и для задачи со стадии transcribed.
	if got := lm.calls.Load(); got != 2 {
		t.Errorf("LLM вызван %d раз, want 2", got)
	}

	cancel()
	<-done
}

// waitRepoStatus ждёт перехода задачи в нужный статус с таймаутом.
func waitRepoStatus(t *testing.T, repo *repository.Repository, meetingID int64, status string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		task, err := repo.TaskByMeeting(context.Background(), meetingID)
		if err == nil && task.Status == status {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	task, _ := repo.TaskByMeeting(context.Background(), meetingID)
	t.Fatalf("задача %d не перешла в статус %s за %v (текущий: %s, ошибка: %s)",
		meetingID, status, timeout, task.Status, task.Error)
}
