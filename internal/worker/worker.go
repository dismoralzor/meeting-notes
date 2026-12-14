// Package worker - фоновая обработка задач: пул воркеров с ограничением
// параллелизма. Диспетчер периодически забирает из БД ожидающие задачи и
// раздаёт воркерам; захват атомарен (один UPDATE в БД), задачи, прерванные
// на промежуточной стадии, продолжаются с неё, а застрявшие в processing
// после аварии возвращаются в очередь при старте пула.
package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/dismoralzor/meeting-notes/internal/llm"
	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/repository"
	"github.com/dismoralzor/meeting-notes/internal/speech"
)

// Store - операции хранения, нужные воркеру. Реализация -
// repository.Repository; в тестах - подмена.
type Store interface {
	PendingTasks(ctx context.Context) ([]model.Task, error)
	// InterruptedTasks - задачи, остановленные прошлым процессом между
	// стадиями (transcribed, summarized); читается разово при старте пула.
	InterruptedTasks(ctx context.Context) ([]model.Task, error)
	// ClaimTask атомарно переводит задачу в processing и возвращает статус,
	// в котором она была до захвата; repository.ErrNotFound - задачу уже
	// забрал другой процесс или она в финальном статусе.
	ClaimTask(ctx context.Context, meetingID int64) (string, error)
	// RecoverOrphanedTasks возвращает в created задачи, застрявшие в
	// processing после аварийной остановки (вызывается при старте пула).
	RecoverOrphanedTasks(ctx context.Context) (int, error)
	MeetingByID(ctx context.Context, id int64) (model.Meeting, error)
	TranscriptionByMeeting(ctx context.Context, meetingID int64) (model.Transcription, error)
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
	jobs         chan job
}

// job - задача для воркера: сама запись и статус, в котором она была до
// захвата (от него зависит, с какой стадии продолжать обработку).
type job struct {
	task model.Task
	prev string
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
		jobs:          make(chan job, workers),
	}
}

// Run запускает диспетчер и воркеров и работает до отмены ctx. Возвращает,
// когда воркеры завершили текущие задачи; недобранные/незавершённые задачи
// возвращаются в created и добираются после перезапуска (см. claim/reset).
func (p *Pool) Run(ctx context.Context) {
	// Восстановление после аварийной остановки прошлого процесса: задачи,
	// застрявшие в processing, возвращаются в очередь до первого тика.
	if n, err := p.store.RecoverOrphanedTasks(ctx); err != nil {
		p.log.Error("recover orphaned tasks", zap.Error(err))
	} else if n > 0 {
		p.log.Info("recovered orphaned tasks", zap.Int("count", n))
	}

	var wg sync.WaitGroup
	for i := 0; i < p.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range p.jobs {
				p.process(ctx, j)
			}
		}()
	}

	// Разовый подбор задач, остановленных прошлым процессом между стадиями:
	// в обычной работе transcribed/summarized проходные (их добирает воркер,
	// уже держащий задачу), поэтому в периодический dispatch они не входят.
	// После запуска воркеров, чтобы канал задач не заблокировал старт.
	p.resumeInterrupted(ctx)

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

// resumeInterrupted разово забирает задачи, остановленные между стадиями
// прошлым процессом, и передаёт воркерам с их прежнего статуса.
func (p *Pool) resumeInterrupted(ctx context.Context) {
	interrupted, err := p.store.InterruptedTasks(ctx)
	if err != nil {
		p.log.Error("list interrupted tasks", zap.Error(err))
		return
	}
	for _, task := range interrupted {
		prev, err := p.store.ClaimTask(ctx, task.MeetingID)
		if err != nil {
			// Забрал другой экземпляр - это норма.
			continue
		}
		select {
		case p.jobs <- job{task: task, prev: prev}:
		case <-ctx.Done():
			p.reset(task.MeetingID)
			return
		}
	}
}

// dispatch перекладывает ожидающие задачи из БД в канал воркеров. Захват -
// один атомарный UPDATE в БД (ClaimTask) ДО отправки в канал: и воркер того
// же процесса на следующем тике, и второй экземпляр приложения задачу
// повторно не получат.
func (p *Pool) dispatch(ctx context.Context) {
	tasks, err := p.store.PendingTasks(ctx)
	if err != nil {
		p.log.Error("list pending tasks", zap.Error(err))
		return
	}
	for _, task := range tasks {
		prev, err := p.store.ClaimTask(ctx, task.MeetingID)
		if errors.Is(err, repository.ErrNotFound) {
			// Задачу только что забрал другой процесс - это норма.
			continue
		}
		if err != nil {
			p.log.Error("claim task", zap.Int64("meeting_id", task.MeetingID), zap.Error(err))
			continue
		}
		select {
		case p.jobs <- job{task: task, prev: prev}:
		case <-ctx.Done():
			// Воркер задачу не получил - возвращаем в очередь.
			p.reset(task.MeetingID)
			return
		}
	}
}

// process - конвейер одной задачи: транскрипция -> transcribed -> выжимка ->
// summarized -> completed. Задача, захваченная с промежуточной стадии,
// продолжается с неё: сохранённая транскрипция не запрашивается у
// speech-клиента повторно. Любая ошибка - в failed с текстом, доступным
// через status. Если приложение останавливается (ctx отменён), задача не
// считается упавшей - возвращается в created (см. fail).
func (p *Pool) process(ctx context.Context, j job) {
	meetingID := j.task.MeetingID
	log := p.log.With(zap.Int64("meeting_id", meetingID))

	meeting, err := p.store.MeetingByID(ctx, meetingID)
	if err != nil {
		p.fail(ctx, meetingID, fmt.Sprintf("read meeting: %v", err))
		return
	}

	var text string
	switch j.prev {
	case model.StatusTranscribed:
		// Падение было после сохранения транскрипции: берём готовый текст
		// из БД, повторный (платный) вызов speech-клиента не нужен.
		tr, err := p.store.TranscriptionByMeeting(ctx, meetingID)
		if err != nil {
			p.fail(ctx, meetingID, fmt.Sprintf("read saved transcription: %v", err))
			return
		}
		text = tr.Text
		log.Info("resume processing from transcribed")
	case model.StatusSummarized:
		// Выжимка уже в БД - осталось зафиксировать завершение.
		if err := p.store.SetTaskStatus(ctx, meetingID, model.StatusCompleted); err != nil {
			p.fail(ctx, meetingID, fmt.Sprintf("set completed status: %v", err))
			return
		}
		log.Info("meeting processed (resumed from summarized)")
		return
	default:
		// Транскрипция с таймаутом на одну операцию.
		speechCtx, cancel := context.WithTimeout(ctx, p.speechTimeout)
		text, err = p.speech.Transcribe(speechCtx, meeting.FilePath)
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
	}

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
