// Package worker - фоновая обработка задач: пул воркеров с ограничением
// параллелизма. Диспетчер периодически забирает из БД задачи в статусе
// created и раздаёт воркерам, поэтому задачи не пропадают ни при перезапуске
// приложения (восстановление незавершённых), ни при retry.
package worker

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/dismoralzor/meeting-notes/internal/llm"
	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/speech"
)

// Store - операции хранения, нужные воркеру. Реализация -
// repository.Repository; в тестах - подмена.
type Store interface {
	TasksInStatus(ctx context.Context, status string) ([]model.Task, error)
	MeetingByID(ctx context.Context, id int64) (model.Meeting, error)
	SetTaskStatus(ctx context.Context, meetingID int64, status string) error
	SaveTranscription(ctx context.Context, meetingID int64, text string) error
	SaveSummary(ctx context.Context, meetingID int64, text string) error
	FailTask(ctx context.Context, meetingID int64, errText string) error
}

// Pool - пул воркеров обработки файлов: не более workers одновременных задач.
type Pool struct {
	store         Store
	speech        speech.Client
	llm           llm.Client
	log           *zap.Logger
	workers       int
	speechTimeout time.Duration
	llmTimeout    time.Duration
	// pollInterval - пауза между опросами БД на новые задачи.
	pollInterval time.Duration
	jobs         chan model.Task
}

// New собирает пул. workers - лимит одновременно обрабатываемых файлов.
func New(store Store, speechClient speech.Client, llmClient llm.Client, log *zap.Logger, workers int, speechTimeout, llmTimeout time.Duration) *Pool {
	return &Pool{
		store:         store,
		speech:        speechClient,
		llm:           llmClient,
		log:           log,
		workers:       workers,
		speechTimeout: speechTimeout,
		llmTimeout:    llmTimeout,
		pollInterval:  500 * time.Millisecond,
		jobs:          make(chan model.Task, workers),
	}
}

// Run запускает диспетчер и воркеров и работает до отмены ctx. Возвращает,
// когда воркеры завершили текущие задачи; недобранные/незавершённые задачи
// возвращаются в created и добираются после перезапуска (см. claim/reset).
func (p *Pool) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < p.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range p.jobs {
				p.process(ctx, task)
			}
		}()
	}

	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()

	// Забираем созданные задачи и при старте, и на каждом тике: задачи могут
	// появляться между тиками, а незавершённые переживают перезапуск.
	p.dispatch(ctx)
	for {
		select {
		case <-ctx.Done():
			close(p.jobs)
			wg.Wait()
			return
		case <-ticker.C:
			p.dispatch(ctx)
		}
	}
}

// dispatch перекладывает задачи в статусе created из БД в канал воркеров.
// Claim (created -> processing) происходит ДО отправки в канал: иначе одна и
// та же задача могла бы быть отдана воркерам дважды между тиками.
func (p *Pool) dispatch(ctx context.Context) {
	tasks, err := p.store.TasksInStatus(ctx, model.StatusCreated)
	if err != nil {
		p.log.Error("list created tasks", zap.Error(err))
		return
	}
	for _, task := range tasks {
		if err := p.store.SetTaskStatus(ctx, task.MeetingID, model.StatusProcessing); err != nil {
			p.log.Error("claim task", zap.Int64("meeting_id", task.MeetingID), zap.Error(err))
			continue
		}
		select {
		case p.jobs <- task:
		case <-ctx.Done():
			// Воркер задачу не получил - возвращаем в очередь.
			p.reset(task.MeetingID)
			return
		}
	}
}

// process - полный конвейер одной задачи: транскрипция -> transcribed ->
// выжимка -> summarized -> completed. Любая ошибка - в failed с текстом,
// доступным через status. Если приложение останавливается (ctx отменён),
// задача не считается упавшей - возвращается в created (см. fail).
func (p *Pool) process(ctx context.Context, task model.Task) {
	meetingID := task.MeetingID
	log := p.log.With(zap.Int64("meeting_id", meetingID))

	meeting, err := p.store.MeetingByID(ctx, meetingID)
	if err != nil {
		p.fail(ctx, meetingID, fmt.Sprintf("read meeting: %v", err))
		return
	}

	// Транскрипция с таймаутом на одну операцию.
	speechCtx, cancel := context.WithTimeout(ctx, p.speechTimeout)
	text, err := p.speech.Transcribe(speechCtx, meeting.FilePath)
	cancel()
	if err != nil {
		p.fail(ctx, meetingID, fmt.Sprintf("transcribe: %v", err))
		return
	}
	if err := p.store.SaveTranscription(ctx, meetingID, text); err != nil {
		p.fail(ctx, meetingID, fmt.Sprintf("save transcription: %v", err))
		return
	}
	log.Info("transcription saved")

	// Выжимка с таймаутом на одну операцию.
	llmCtx, cancel := context.WithTimeout(ctx, p.llmTimeout)
	summary, err := p.llm.Summarize(llmCtx, text)
	cancel()
	if err != nil {
		p.fail(ctx, meetingID, fmt.Sprintf("summarize: %v", err))
		return
	}
	if err := p.store.SaveSummary(ctx, meetingID, summary); err != nil {
		p.fail(ctx, meetingID, fmt.Sprintf("save summary: %v", err))
		return
	}

	if err := p.store.SetTaskStatus(ctx, meetingID, model.StatusCompleted); err != nil {
		p.fail(ctx, meetingID, fmt.Sprintf("set completed status: %v", err))
		return
	}
	log.Info("meeting processed")
}

// fail фиксирует ошибку задачи. Отмена контекста при остановке приложения -
// не ошибка обработки: задачу возвращаем в created, чтобы она добралась
// позже (согласованный статус при graceful shutdown).
func (p *Pool) fail(ctx context.Context, meetingID int64, errText string) {
	if ctx.Err() != nil {
		p.reset(meetingID)
		return
	}

	if err := p.store.FailTask(ctx, meetingID, errText); err != nil {
		p.log.Error("fail task", zap.Int64("meeting_id", meetingID), zap.Error(err))
		return
	}
	p.log.Warn("task failed", zap.Int64("meeting_id", meetingID), zap.String("error", errText))
}

// reset возвращает задачу в created под свежим коротким контекстом:
// контекст пула уже отменён, БД-запрос под ним может не пройти.
func (p *Pool) reset(meetingID int64) {
	resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.store.SetTaskStatus(resetCtx, meetingID, model.StatusCreated); err != nil {
		p.log.Error("reset task to created on shutdown", zap.Int64("meeting_id", meetingID), zap.Error(err))
	}
}
