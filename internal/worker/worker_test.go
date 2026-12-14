package worker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/repository"
)

// fakeStore - подмена хранилища для тестов воркера; все операции под мьютексом,
// чтобы тесты под -race были честными.
type fakeStore struct {
	mu        sync.Mutex
	meetings  map[int64]model.Meeting
	tasks     map[int64]model.Task
	texts     map[int64]string
	summaries map[int64]string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		meetings:  map[int64]model.Meeting{},
		tasks:     map[int64]model.Task{},
		texts:     map[int64]string{},
		summaries: map[int64]string{},
	}
}

func (f *fakeStore) addTask(m model.Meeting) {
	f.addTaskWithStatus(m, model.StatusCreated)
}

func (f *fakeStore) addTaskWithStatus(m model.Meeting, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.meetings[m.ID] = m
	f.tasks[m.ID] = model.Task{MeetingID: m.ID, Status: status}
}

func (f *fakeStore) PendingTasks(_ context.Context) ([]model.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.Task
	for _, t := range f.tasks {
		if t.Status == model.StatusCreated {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakeStore) InterruptedTasks(_ context.Context) ([]model.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.Task
	for _, t := range f.tasks {
		if t.Status == model.StatusTranscribed || t.Status == model.StatusSummarized {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakeStore) ClaimTask(_ context.Context, meetingID int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[meetingID]
	if !ok || (t.Status != model.StatusCreated && t.Status != model.StatusTranscribed && t.Status != model.StatusSummarized) {
		return "", repository.ErrNotFound
	}
	prev := t.Status
	t.Status = model.StatusProcessing
	f.tasks[meetingID] = t
	return prev, nil
}

func (f *fakeStore) RecoverOrphanedTasks(_ context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for id, t := range f.tasks {
		if t.Status == model.StatusProcessing {
			t.Status = model.StatusCreated
			f.tasks[id] = t
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) TranscriptionByMeeting(_ context.Context, meetingID int64) (model.Transcription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	text, ok := f.texts[meetingID]
	if !ok {
		return model.Transcription{}, repository.ErrNotFound
	}
	return model.Transcription{MeetingID: meetingID, Text: text}, nil
}

func (f *fakeStore) MeetingByID(_ context.Context, id int64) (model.Meeting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.meetings[id]
	if !ok {
		return model.Meeting{}, errors.New("not found")
	}
	return m, nil
}

func (f *fakeStore) SetTaskStatus(_ context.Context, meetingID int64, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[meetingID]
	if !ok {
		return errors.New("not found")
	}
	t.Status = status
	f.tasks[meetingID] = t
	return nil
}

func (f *fakeStore) SaveTranscription(_ context.Context, meetingID int64, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts[meetingID] = text
	t := f.tasks[meetingID]
	t.Status = model.StatusTranscribed
	f.tasks[meetingID] = t
	return nil
}

func (f *fakeStore) SaveSummary(_ context.Context, meetingID int64, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summaries[meetingID] = text
	t := f.tasks[meetingID]
	t.Status = model.StatusSummarized
	f.tasks[meetingID] = t
	return nil
}

func (f *fakeStore) FailTask(_ context.Context, meetingID int64, errText string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tasks[meetingID]
	t.Status = model.StatusFailed
	t.Error = errText
	f.tasks[meetingID] = t
	return nil
}

func (f *fakeStore) task(meetingID int64) model.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tasks[meetingID]
}

// fakeSpeech - подмена speech-клиента с настраиваемым поведением.
type fakeSpeech struct {
	delay time.Duration
	err   error
	// calls - всего вызовов; current/max - параллельные для теста лимита.
	calls   atomic.Int32
	current atomic.Int32
	max     atomic.Int32
}

func (f *fakeSpeech) Transcribe(ctx context.Context, _ string) (string, error) {
	f.calls.Add(1)
	cur := f.current.Add(1)
	for {
		old := f.max.Load()
		if cur <= old {
			break
		}
		if f.max.CompareAndSwap(old, cur) {
			break
		}
	}
	defer f.current.Add(-1)

	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if f.err != nil {
		return "", f.err
	}
	return "текст транскрипции", nil
}

// fakeLLM - подмена LLM-клиента со счётчиком вызовов.
type fakeLLM struct {
	err   error
	calls atomic.Int32
}

func (f *fakeLLM) Summarize(_ context.Context, _ string) (string, error) {
	f.calls.Add(1)
	return "выжимка", f.err
}

func (f *fakeLLM) Chat(_ context.Context, _, _ string) (string, error) {
	return "ответ", f.err
}

func newTestPool(store *fakeStore, sp speechClient, workers int) *Pool {
	return New(store, sp, &fakeLLM{}, zap.NewNop(), workers, 30*time.Second, 30*time.Second)
}

// speechClient - алиас интерфейса, чтобы сигнатура хелпера была короче.
type speechClient = interface {
	Transcribe(ctx context.Context, filePath string) (string, error)
}

func TestPool_ProcessesTaskToCompleted(t *testing.T) {
	store := newFakeStore()
	store.addTask(model.Meeting{ID: 1, UserID: "u1", FilePath: "a.mp3"})

	pool := newTestPool(store, &fakeSpeech{}, 2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(done)
	}()

	waitStatus(t, store, 1, model.StatusCompleted, 5*time.Second)

	if got := store.texts[1]; got != "текст транскрипции" {
		t.Errorf("transcription = %q", got)
	}
	if got := store.summaries[1]; got != "выжимка" {
		t.Errorf("summary = %q", got)
	}

	cancel()
	<-done
}

func TestPool_SpeechErrorFailsTask(t *testing.T) {
	store := newFakeStore()
	store.addTask(model.Meeting{ID: 1, UserID: "u1", FilePath: "a.mp3"})

	pool := newTestPool(store, &fakeSpeech{err: errors.New("provider down")}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(done)
	}()

	waitStatus(t, store, 1, model.StatusFailed, 5*time.Second)

	if got := store.task(1).Error; got == "" {
		t.Error("текст ошибки не сохранён")
	}

	cancel()
	<-done
}

// Отмена контекста во время обработки - не ошибка: задача возвращается в
// created, чтобы добраться после перезапуска.
func TestPool_CancelResetsTaskToCreated(t *testing.T) {
	store := newFakeStore()
	store.addTask(model.Meeting{ID: 1, UserID: "u1", FilePath: "a.mp3"})

	// Клиент ждёт дольше, чем живёт ctx пула.
	pool := newTestPool(store, &fakeSpeech{delay: 10 * time.Second}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(done)
	}()

	// Даём воркеру взять задачу, затем отменяем контекст.
	waitStatus(t, store, 1, model.StatusProcessing, 5*time.Second)
	cancel()
	<-done

	if got := store.task(1).Status; got != model.StatusCreated {
		t.Errorf("Status = %q, want created (задача возвращена в очередь)", got)
	}
}

// Лимит параллелизма: при 5 задачах и 2 воркерах одновременно обрабатывается
// не более 2 файлов.
func TestPool_ParallelismLimit(t *testing.T) {
	store := newFakeStore()
	for i := int64(1); i <= 5; i++ {
		store.addTask(model.Meeting{ID: i, UserID: "u1", FilePath: "a.mp3"})
	}

	sp := &fakeSpeech{delay: 100 * time.Millisecond}
	pool := newTestPool(store, sp, 2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(done)
	}()

	for i := int64(1); i <= 5; i++ {
		waitStatus(t, store, i, model.StatusCompleted, 10*time.Second)
	}

	if got := sp.max.Load(); got > 2 {
		t.Errorf("одновременно обрабатывалось %d файлов, лимит 2", got)
	}

	cancel()
	<-done
}

// Claim в диспетчере: задача, отданная воркеру, не отправляется повторно на
// следующем тике.
func TestPool_NoDuplicateDispatch(t *testing.T) {
	store := newFakeStore()
	store.addTask(model.Meeting{ID: 1, UserID: "u1", FilePath: "a.mp3"})

	sp := &fakeSpeech{delay: 200 * time.Millisecond}
	pool := New(store, sp, &fakeLLM{}, zap.NewNop(), 1, 30*time.Second, 30*time.Second)
	pool.pollInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(done)
	}()

	// Ждём завершения, а затем ещё несколько тиков - повторной обработки
	// быть не должно: claim перевёл задачу в processing ещё до отправки
	// в канал, диспетчер больше не выбирает её.
	waitStatus(t, store, 1, model.StatusCompleted, 5*time.Second)
	time.Sleep(3 * pool.pollInterval)

	if got := store.task(1).Status; got != model.StatusCompleted {
		t.Errorf("Status = %q после тиков диспетчера, want completed", got)
	}

	cancel()
	<-done
}

// Возобновление со стадии transcribed: транскрипция уже в хранилище, поэтому
// speech-клиент не вызывается повторно - только выжимка и завершение.
func TestPool_ResumeFromTranscribed(t *testing.T) {
	store := newFakeStore()
	store.addTaskWithStatus(model.Meeting{ID: 1, UserID: "u1", FilePath: "a.mp3"}, model.StatusTranscribed)
	store.texts[1] = "готовая транскрипция"

	// Если воркер всё же позовёт speech-клиента, задача упадёт - тест это увидит.
	sp := &fakeSpeech{err: errors.New("speech-клиент не должен вызываться")}
	pool := newTestPool(store, sp, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(done)
	}()

	waitStatus(t, store, 1, model.StatusCompleted, 5*time.Second)

	if got := sp.calls.Load(); got != 0 {
		t.Errorf("speech-клиент вызван %d раз при resume со стадии transcribed, want 0", got)
	}
	if got := store.summaries[1]; got != "выжимка" {
		t.Errorf("summary = %q, want выжимка", got)
	}

	cancel()
	<-done
}

// Аварийная остановка оставила задачу в processing: при старте пул возвращает
// её в очередь (recover) и дообрабатывает с самого начала.
func TestPool_RecoversOrphanedOnStart(t *testing.T) {
	store := newFakeStore()
	store.addTaskWithStatus(model.Meeting{ID: 1, UserID: "u1", FilePath: "a.mp3"}, model.StatusProcessing)

	sp := &fakeSpeech{}
	pool := newTestPool(store, sp, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(done)
	}()

	waitStatus(t, store, 1, model.StatusCompleted, 5*time.Second)

	if got := sp.calls.Load(); got != 1 {
		t.Errorf("speech-клиент вызван %d раз, want 1 (обработка начата заново)", got)
	}

	cancel()
	<-done
}

// waitStatus ждёт перехода задачи в нужный статус с таймаутом.
func waitStatus(t *testing.T, store *fakeStore, meetingID int64, status string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if store.task(meetingID).Status == status {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("задача %d не перешла в статус %s за %v (текущий: %s)",
		meetingID, status, timeout, store.task(meetingID).Status)
}
