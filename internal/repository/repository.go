// Package repository - слой работы с PostgreSQL: все SQL-запросы и
// транзакции сосредоточены здесь, бизнес-логика работает только с моделями.
package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/dismoralzor/meeting-notes/internal/model"
)

// Ошибки слоя хранения. Чужая встреча сознательно отвечает ErrNotFound:
// пользователь не должен узнать о существовании чужих данных.
var (
	ErrNotFound  = errors.New("meeting not found")
	ErrNotFailed = errors.New("task is not in failed status")
)

// Repository - фасад над соединением с PostgreSQL.
type Repository struct {
	db *sql.DB
}

// New создаёт репозиторий поверх готового соединения.
func New(db *sql.DB) *Repository {
	return &Repository{db: db}
}

// EnsureUser создаёт пользователя при первом обращении; повторные вызовы
// безопасны (INSERT ... ON CONFLICT DO NOTHING).
func (r *Repository) EnsureUser(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO users (id) VALUES ($1) ON CONFLICT (id) DO NOTHING`, id)
	if err != nil {
		return fmt.Errorf("ensure user: %w", err)
	}
	return nil
}

// CreateMeetingWithTask создаёт встречу и задачу обработки в статусе created
// одной транзакцией: без встречи задача бессмысленна, без задачи встреча
// никогда не обработается - половинчатого состояния быть не должно.
func (r *Repository) CreateMeetingWithTask(ctx context.Context, userID, title, filePath string) (model.Meeting, model.Task, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Meeting{}, model.Task{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	var m model.Meeting
	err = tx.QueryRowContext(ctx,
		`INSERT INTO meetings (user_id, title, file_path) VALUES ($1, $2, $3)
		 RETURNING id, user_id, title, file_path, created_at`,
		userID, title, filePath).
		Scan(&m.ID, &m.UserID, &m.Title, &m.FilePath, &m.CreatedAt)
	if err != nil {
		return model.Meeting{}, model.Task{}, fmt.Errorf("insert meeting: %w", err)
	}

	var t model.Task
	err = tx.QueryRowContext(ctx,
		`INSERT INTO tasks (meeting_id, status) VALUES ($1, $2)
		 RETURNING id, meeting_id, status, error, created_at, updated_at`,
		m.ID, model.StatusCreated).
		Scan(&t.ID, &t.MeetingID, &t.Status, &t.Error, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return model.Meeting{}, model.Task{}, fmt.Errorf("insert task: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.Meeting{}, model.Task{}, fmt.Errorf("commit: %w", err)
	}
	return m, t, nil
}

// Meeting возвращает встречу пользователя по id. Чужая или несуществующая -
// ErrNotFound (см. комментарий к ошибке выше).
func (r *Repository) Meeting(ctx context.Context, userID string, id int64) (model.Meeting, error) {
	var m model.Meeting
	err := r.db.QueryRowContext(ctx,
		`SELECT id, user_id, title, file_path, created_at
		 FROM meetings WHERE id = $1 AND user_id = $2`, id, userID).
		Scan(&m.ID, &m.UserID, &m.Title, &m.FilePath, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Meeting{}, ErrNotFound
	}
	if err != nil {
		return model.Meeting{}, fmt.Errorf("select meeting: %w", err)
	}
	return m, nil
}

// MeetingByID возвращает встречу без фильтра по пользователю - для
// внутреннего использования (воркер обрабатывает задачи любых пользователей).
func (r *Repository) MeetingByID(ctx context.Context, id int64) (model.Meeting, error) {
	var m model.Meeting
	err := r.db.QueryRowContext(ctx,
		`SELECT id, user_id, title, file_path, created_at
		 FROM meetings WHERE id = $1`, id).
		Scan(&m.ID, &m.UserID, &m.Title, &m.FilePath, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Meeting{}, ErrNotFound
	}
	if err != nil {
		return model.Meeting{}, fmt.Errorf("select meeting: %w", err)
	}
	return m, nil
}

// TaskByMeeting возвращает задачу обработки встречи.
func (r *Repository) TaskByMeeting(ctx context.Context, meetingID int64) (model.Task, error) {
	var t model.Task
	err := r.db.QueryRowContext(ctx,
		`SELECT id, meeting_id, status, error, created_at, updated_at
		 FROM tasks WHERE meeting_id = $1`, meetingID).
		Scan(&t.ID, &t.MeetingID, &t.Status, &t.Error, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Task{}, ErrNotFound
	}
	if err != nil {
		return model.Task{}, fmt.Errorf("select task: %w", err)
	}
	return t, nil
}

// TasksInStatus возвращает задачи в заданном статусе - например, created для
// очереди воркера и восстановления незавершённых после перезапуска.
func (r *Repository) TasksInStatus(ctx context.Context, status string) ([]model.Task, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, meeting_id, status, error, created_at, updated_at
		 FROM tasks WHERE status = $1 ORDER BY id`, status)
	if err != nil {
		return nil, fmt.Errorf("select tasks by status: %w", err)
	}
	defer rows.Close()

	var out []model.Task
	for rows.Next() {
		var t model.Task
		if err := rows.Scan(&t.ID, &t.MeetingID, &t.Status, &t.Error, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tasks: %w", err)
	}
	return out, nil
}

// PendingTasks возвращает новые задачи (created) для очереди воркера.
// Промежуточные статусы сюда не входят: transcribed/summarized - это либо
// задача, которую прямо сейчас добирает воркер, либо след аварии - такие
// задачи разово подбираются при старте через InterruptedTasks.
func (r *Repository) PendingTasks(ctx context.Context) ([]model.Task, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, meeting_id, status, error, created_at, updated_at
		 FROM tasks WHERE status = $1 ORDER BY id`,
		model.StatusCreated)
	if err != nil {
		return nil, fmt.Errorf("select pending tasks: %w", err)
	}
	defer rows.Close()

	var out []model.Task
	for rows.Next() {
		var t model.Task
		if err := rows.Scan(&t.ID, &t.MeetingID, &t.Status, &t.Error, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tasks: %w", err)
	}
	return out, nil
}

// ClaimTask атомарно переводит задачу в processing и возвращает статус, в
// котором она была до захвата (по нему воркер понимает, с какой стадии
// продолжать). Единственная успешная попытка захвата решается в БД: второй
// процесс, пришедший с тем же meeting_id, под блокировкой строки перечитает
// условие и получит 0 строк - ErrNotFound.
func (r *Repository) ClaimTask(ctx context.Context, meetingID int64) (string, error) {
	var prev string
	err := r.db.QueryRowContext(ctx,
		`WITH old AS (
		     SELECT status FROM tasks WHERE meeting_id = $1
		 )
		 UPDATE tasks t SET status = $2, updated_at = now()
		 FROM old
		 WHERE t.meeting_id = $1 AND t.status IN ($3, $4, $5)
		 RETURNING old.status`,
		meetingID, model.StatusProcessing,
		model.StatusCreated, model.StatusTranscribed, model.StatusSummarized).
		Scan(&prev)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("claim task: %w", err)
	}
	return prev, nil
}

// RecoverOrphanedTasks возвращает в created задачи, застрявшие в processing
// после аварийной остановки процесса-владельца. Вызывается один раз при
// старте пула. Рассчитано на один экземпляр приложения: при нескольких
// одновременных процессах понадобился бы таймаут владения (stale timeout),
// чтобы не отбирать задачи у живого соседа.
func (r *Repository) RecoverOrphanedTasks(ctx context.Context) (int, error) {
	res, err := r.db.ExecContext(ctx,
		`UPDATE tasks SET status = $2, updated_at = now() WHERE status = $1`,
		model.StatusProcessing, model.StatusCreated)
	if err != nil {
		return 0, fmt.Errorf("recover orphaned tasks: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// InterruptedTasks возвращает задачи, на которых прошлый процесс остановился
// между стадиями (transcribed, summarized): сохранённые результаты уже в БД,
// воркер продолжает такую задачу с места остановки. Вызывается разово при
// старте пула: в обычной работе эти статусы проходные, и постоянный выбор
// по ним приводил бы к повторному захвату задачи, которую обрабатывает
// другой воркер.
func (r *Repository) InterruptedTasks(ctx context.Context) ([]model.Task, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, meeting_id, status, error, created_at, updated_at
		 FROM tasks WHERE status IN ($1, $2) ORDER BY id`,
		model.StatusTranscribed, model.StatusSummarized)
	if err != nil {
		return nil, fmt.Errorf("select interrupted tasks: %w", err)
	}
	defer rows.Close()

	var out []model.Task
	for rows.Next() {
		var t model.Task
		if err := rows.Scan(&t.ID, &t.MeetingID, &t.Status, &t.Error, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tasks: %w", err)
	}
	return out, nil
}

// TranscriptionByMeeting возвращает транскрипцию без фильтра по пользователю:
// воркер продолжает обработку со стадии transcribed и читает уже сохранённый
// текст вместо повторного вызова speech-клиента.
func (r *Repository) TranscriptionByMeeting(ctx context.Context, meetingID int64) (model.Transcription, error) {
	var tr model.Transcription
	err := r.db.QueryRowContext(ctx,
		`SELECT meeting_id, text, created_at FROM transcriptions WHERE meeting_id = $1`, meetingID).
		Scan(&tr.MeetingID, &tr.Text, &tr.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Transcription{}, ErrNotFound
	}
	if err != nil {
		return model.Transcription{}, fmt.Errorf("select transcription: %w", err)
	}
	return tr, nil
}

// SetTaskStatus переводит задачу встречи в новый статус (updated_at обновляется).
func (r *Repository) SetTaskStatus(ctx context.Context, meetingID int64, status string) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE tasks SET status = $2, updated_at = now() WHERE meeting_id = $1`,
		meetingID, status)
	if err != nil {
		return fmt.Errorf("update task status: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SaveTranscription сохраняет текст транскрипции и переводит задачу в
// transcribed одной транзакцией: текст без статуса выглядел бы как
// необработанная встреча.
func (r *Repository) SaveTranscription(ctx context.Context, meetingID int64, text string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO transcriptions (meeting_id, text) VALUES ($1, $2)
		 ON CONFLICT (meeting_id) DO UPDATE SET text = EXCLUDED.text, created_at = now()`,
		meetingID, text); err != nil {
		return fmt.Errorf("upsert transcription: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET status = $2, updated_at = now() WHERE meeting_id = $1`,
		meetingID, model.StatusTranscribed); err != nil {
		return fmt.Errorf("update task status: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// SaveSummary сохраняет краткую выжимку и переводит задачу в summarized
// одной транзакцией.
func (r *Repository) SaveSummary(ctx context.Context, meetingID int64, text string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO summaries (meeting_id, text) VALUES ($1, $2)
		 ON CONFLICT (meeting_id) DO UPDATE SET text = EXCLUDED.text, created_at = now()`,
		meetingID, text); err != nil {
		return fmt.Errorf("upsert summary: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET status = $2, updated_at = now() WHERE meeting_id = $1`,
		meetingID, model.StatusSummarized); err != nil {
		return fmt.Errorf("update task status: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// FailTask переводит задачу в failed с текстом ошибки одной операцией:
// ошибка без смены статуса затерялась бы.
func (r *Repository) FailTask(ctx context.Context, meetingID int64, errText string) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE tasks SET status = $2, error = $3, updated_at = now() WHERE meeting_id = $1`,
		meetingID, model.StatusFailed, errText)
	if err != nil {
		return fmt.Errorf("fail task: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RetryTask возвращает задачу из failed в created для повторной обработки.
// Успешно завершённую встречу повторно не запускаем (см. ТЗ про retry).
func (r *Repository) RetryTask(ctx context.Context, meetingID int64) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE tasks SET status = $2, error = '', updated_at = now()
		 WHERE meeting_id = $1 AND status = $3`,
		meetingID, model.StatusCreated, model.StatusFailed)
	if err != nil {
		return fmt.Errorf("retry task: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFailed
	}
	return nil
}

// Transcription возвращает транскрипцию встречи пользователя (get).
func (r *Repository) Transcription(ctx context.Context, userID string, meetingID int64) (model.Transcription, error) {
	var t model.Transcription
	err := r.db.QueryRowContext(ctx,
		`SELECT t.meeting_id, t.text, t.created_at
		 FROM transcriptions t
		 JOIN meetings m ON m.id = t.meeting_id
		 WHERE t.meeting_id = $1 AND m.user_id = $2`, meetingID, userID).
		Scan(&t.MeetingID, &t.Text, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Transcription{}, ErrNotFound
	}
	if err != nil {
		return model.Transcription{}, fmt.Errorf("select transcription: %w", err)
	}
	return t, nil
}

// Summary возвращает выжимку встречи пользователя.
func (r *Repository) Summary(ctx context.Context, userID string, meetingID int64) (model.Summary, error) {
	var s model.Summary
	err := r.db.QueryRowContext(ctx,
		`SELECT s.meeting_id, s.text, s.created_at
		 FROM summaries s
		 JOIN meetings m ON m.id = s.meeting_id
		 WHERE s.meeting_id = $1 AND m.user_id = $2`, meetingID, userID).
		Scan(&s.MeetingID, &s.Text, &s.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Summary{}, ErrNotFound
	}
	if err != nil {
		return model.Summary{}, fmt.Errorf("select summary: %w", err)
	}
	return s, nil
}

// ListMeetings возвращает встречи пользователя со статусом и выжимкой (list).
func (r *Repository) ListMeetings(ctx context.Context, userID string) ([]model.MeetingListItem, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT m.id, m.user_id, m.title, m.file_path, m.created_at,
		        COALESCE(t.status, ''), COALESCE(t.error, ''),
		        COALESCE(s.text, '')
		 FROM meetings m
		 LEFT JOIN tasks t ON t.meeting_id = m.id
		 LEFT JOIN summaries s ON s.meeting_id = m.id
		 WHERE m.user_id = $1
		 ORDER BY m.created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list meetings: %w", err)
	}
	defer rows.Close()

	var out []model.MeetingListItem
	for rows.Next() {
		var item model.MeetingListItem
		var taskErr string
		if err := rows.Scan(&item.Meeting.ID, &item.Meeting.UserID, &item.Meeting.Title,
			&item.Meeting.FilePath, &item.Meeting.CreatedAt,
			&item.Status, &taskErr, &item.Summary); err != nil {
			return nil, fmt.Errorf("scan meeting: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate meetings: %w", err)
	}
	return out, nil
}

// FindMeetings ищет по транскрипциям и выжимкам только среди встреч
// пользователя (find). Snippet - короткий фрагмент вокруг совпадения.
func (r *Repository) FindMeetings(ctx context.Context, userID, keyword string) ([]model.MeetingListItem, error) {
	pattern := "%" + keyword + "%"
	rows, err := r.db.QueryContext(ctx,
		`SELECT m.id, m.user_id, m.title, m.file_path, m.created_at,
		        COALESCE(t.status, ''), COALESCE(tr.text, ''), COALESCE(s.text, '')
		 FROM meetings m
		 LEFT JOIN tasks t ON t.meeting_id = m.id
		 LEFT JOIN transcriptions tr ON tr.meeting_id = m.id
		 LEFT JOIN summaries s ON s.meeting_id = m.id
		 WHERE m.user_id = $1
		   AND (tr.text ILIKE $2 OR s.text ILIKE $2)
		 ORDER BY m.created_at DESC`, userID, pattern)
	if err != nil {
		return nil, fmt.Errorf("find meetings: %w", err)
	}
	defer rows.Close()

	var out []model.MeetingListItem
	for rows.Next() {
		var item model.MeetingListItem
		var transcription string
		if err := rows.Scan(&item.Meeting.ID, &item.Meeting.UserID, &item.Meeting.Title,
			&item.Meeting.FilePath, &item.Meeting.CreatedAt,
			&item.Status, &transcription, &item.Summary); err != nil {
			return nil, fmt.Errorf("scan meeting: %w", err)
		}
		item.Snippet = snippet(transcription, item.Summary, keyword)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate meetings: %w", err)
	}
	return out, nil
}

// snippet вырезает фрагмент вокруг первого вхождения keyword из того текста,
// где совпадение есть (сначала транскрипция, потом выжимка). Запрос в БД
// сделан через ILIKE, поэтому ищем тоже без учёта регистра.
func snippet(transcription, summary, keyword string) string {
	const width = 120
	text := transcription
	if idx := indexFold(text, keyword); idx < 0 {
		text = summary
	}
	idx := indexFold(text, keyword)
	if idx < 0 {
		return ""
	}
	// Режем по рунам, а не по байтам: иначе многобайтовые символы
	// на краях фрагмента превращаются в битый текст.
	runes := []rune(text)
	match := len([]rune(text[:idx]))
	start := match - width/2
	if start < 0 {
		start = 0
	}
	end := match + len([]rune(keyword)) + width/2
	if end > len(runes) {
		end = len(runes)
	}
	return string(runes[start:end])
}

func indexFold(s, sub string) int {
	return strings.Index(strings.ToLower(s), strings.ToLower(sub))
}

// DeleteMeeting удаляет встречу пользователя; транскрипция, выжимка, задача
// и история чата удаляются каскадом (ON DELETE CASCADE).
func (r *Repository) DeleteMeeting(ctx context.Context, userID string, id int64) error {
	res, err := r.db.ExecContext(ctx,
		`DELETE FROM meetings WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return fmt.Errorf("delete meeting: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SaveChatMessage сохраняет пару "вопрос-ответ" по встрече.
func (r *Repository) SaveChatMessage(ctx context.Context, meetingID int64, question, answer string) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO chat_history (meeting_id, question, answer) VALUES ($1, $2, $3)`,
		meetingID, question, answer)
	if err != nil {
		return fmt.Errorf("insert chat message: %w", err)
	}
	return nil
}

// ChatHistory возвращает историю вопросов по встрече пользователя.
func (r *Repository) ChatHistory(ctx context.Context, userID string, meetingID int64) ([]model.ChatMessage, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT c.id, c.meeting_id, c.question, c.answer, c.created_at
		 FROM chat_history c
		 JOIN meetings m ON m.id = c.meeting_id
		 WHERE c.meeting_id = $1 AND m.user_id = $2
		 ORDER BY c.created_at`, meetingID, userID)
	if err != nil {
		return nil, fmt.Errorf("select chat history: %w", err)
	}
	defer rows.Close()

	var out []model.ChatMessage
	for rows.Next() {
		var msg model.ChatMessage
		if err := rows.Scan(&msg.ID, &msg.MeetingID, &msg.Question, &msg.Answer, &msg.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan chat message: %w", err)
		}
		out = append(out, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chat history: %w", err)
	}
	return out, nil
}
