// Package cli - пользовательский интерфейс командной строки: REPL-сессия и
// one-shot команды. Тонкий адаптер: парсит ввод, вызывает сервисный слой и
// печатает результат; бизнес-логики здесь нет.
package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dismoralzor/meeting-notes/internal/model"
	"github.com/dismoralzor/meeting-notes/internal/repository"
	"github.com/dismoralzor/meeting-notes/internal/service"
)

const usage = `Команды:
  start              регистрация пользователя (выполняется и автоматически)
  user <id>          сменить пользователя текущей сессии
  load <path>        загрузить файл встречи на обработку
  list               список ваших встреч
  status <id>        статус обработки встречи
  get <id>           полная транскрипция встречи
  find <keyword>     поиск по вашим встречам
  chat <id> <text>   вопрос по материалам встречи
  retry <id>         повторить обработку неуспешной задачи
  delete <id>        удалить встречу
  help               эта справка
  exit               завершить сессию`

// App - CLI-адаптер поверх сервисного слоя.
type App struct {
	svc    *service.Service
	userID string
	out    io.Writer
}

// New создаёт CLI-приложение для заданного пользователя.
func New(svc *service.Service, userID string, out io.Writer) *App {
	return &App{svc: svc, userID: userID, out: out}
}

// Run исполняет команды. args непустой - one-shot режим (одна команда из
// аргументов командной строки); иначе - интерактивная REPL-сессия, в которой
// живёт и воркер-пул: асинхронная обработка продолжается, пока открыта
// сессия. Выход: команда exit, EOF или отмена ctx (сигнал).
func (a *App) Run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		if err := a.execute(ctx, strings.Join(args, " ")); err != nil {
			return errors.New(errText(err))
		}
		return nil
	}

	if err := a.svc.Register(ctx, a.userID); err != nil {
		return fmt.Errorf("register user: %w", err)
	}

	// Чтение stdin - в отдельной горутине: Scanner блокируется на вводе, а
	// выход по сигналу (ctx.Done) должен срабатывать и во время ожидания
	// команды от пользователя.
	lines := make(chan string)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()

	fmt.Fprintf(a.out, "умный помощник для конспектирования встреч (пользователь: %s)\n%s\n", a.userID, usage)
	for {
		fmt.Fprint(a.out, "> ")
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			quit, err := a.executeLine(ctx, line)
			if err != nil {
				fmt.Fprintln(a.out, "ошибка:", errText(err))
			}
			if quit {
				return nil
			}
		}
	}
}

// executeLine выполняет одну строку команды; quit = пользователь просит выход.
func (a *App) executeLine(ctx context.Context, line string) (quit bool, err error) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false, nil
	}
	if fields[0] == "exit" || fields[0] == "quit" {
		return true, nil
	}
	return false, a.execute(ctx, line)
}

// execute разбирает команду и вызывает сервисный слой. Текстовые аргументы
// (путь, фраза поиска, вопрос) собираются из оставшихся слов строки.
func (a *App) execute(ctx context.Context, line string) error {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return nil
	}

	name, rest := fields[0], fields[1:]
	// joined - текстовый аргумент целиком (путь, фраза, вопрос).
	joined := strings.Join(rest, " ")

	switch name {
	case "start":
		if err := a.svc.Register(ctx, a.userID); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "пользователь зарегистрирован: %s\n", a.userID)

	case "user":
		if len(rest) == 0 {
			return errors.New("укажите идентификатор: user <id>")
		}
		a.userID = rest[0]
		if err := a.svc.Register(ctx, a.userID); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "текущий пользователь: %s\n", a.userID)

	case "load":
		meeting, err := a.svc.Load(ctx, a.userID, joined)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.out, "встреча создана: id=%d (%s), задача обработки поставлена в очередь\n",
			meeting.ID, meeting.Title)

	case "list":
		items, err := a.svc.List(ctx, a.userID)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			fmt.Fprintln(a.out, "встреч пока нет")
			return nil
		}
		for _, item := range items {
			a.printListItem(item)
		}

	case "status":
		id, err := parseID(joined, "status <id>")
		if err != nil {
			return err
		}
		_, task, err := a.svc.Status(ctx, a.userID, id)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.out, "id=%d статус=%s создана=%s обновлена=%s\n",
			id, task.Status, fmtTime(task.CreatedAt), fmtTime(task.UpdatedAt))
		if task.Error != "" {
			fmt.Fprintf(a.out, "ошибка обработки: %s\n", task.Error)
		}

	case "get":
		id, err := parseID(joined, "get <id>")
		if err != nil {
			return err
		}
		tr, err := a.svc.Get(ctx, a.userID, id)
		if err != nil {
			return err
		}
		fmt.Fprintln(a.out, tr.Text)
		// Выжимка появляется позже транскрипции; показываем, когда готова.
		if sm, err := a.svc.GetSummary(ctx, a.userID, id); err == nil {
			fmt.Fprintf(a.out, "\nвыжимка:\n%s\n", sm.Text)
		}

	case "find":
		items, err := a.svc.Find(ctx, a.userID, joined)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			fmt.Fprintln(a.out, "ничего не найдено")
			return nil
		}
		for _, item := range items {
			a.printListItem(item)
			if item.Snippet != "" {
				fmt.Fprintf(a.out, "    ...%s...\n", item.Snippet)
			}
		}

	case "chat":
		if len(rest) < 2 {
			return errors.New("укажите встречу и вопрос: chat <id> <text>")
		}
		id, err := parseID(rest[0], "chat <id> <text>")
		if err != nil {
			return err
		}
		answer, err := a.svc.Chat(ctx, a.userID, id, strings.Join(rest[1:], " "))
		if err != nil {
			return err
		}
		fmt.Fprintln(a.out, answer)

	case "retry":
		id, err := parseID(joined, "retry <id>")
		if err != nil {
			return err
		}
		if err := a.svc.Retry(ctx, a.userID, id); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "задача возвращена в обработку")

	case "delete":
		id, err := parseID(joined, "delete <id>")
		if err != nil {
			return err
		}
		if err := a.svc.Delete(ctx, a.userID, id); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "встреча удалена")

	case "help":
		fmt.Fprintln(a.out, usage)

	default:
		return fmt.Errorf("неизвестная команда %q (справка: help)", name)
	}

	return nil
}

// printListItem - строка выдачи list/find: id, дата, статус, выжимка.
func (a *App) printListItem(item model.MeetingListItem) {
	summary := item.Summary
	if r := []rune(summary); len(r) > 80 {
		summary = string(r[:80]) + "..."
	}
	fmt.Fprintf(a.out, "id=%d %s статус=%s %s %s\n",
		item.Meeting.ID, fmtTime(item.Meeting.CreatedAt), item.Status, item.Meeting.Title, summary)
}

// parseID разбирает числовой идентификатор встречи.
func parseID(arg, hint string) (int64, error) {
	if arg == "" {
		return 0, fmt.Errorf("укажите идентификатор встречи: %s", hint)
	}
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("идентификатор должен быть числом: %s", arg)
	}
	return id, nil
}

// fmtTime - короткий формат дат в выдаче CLI.
func fmtTime(t time.Time) string {
	return t.Format("2006-01-02 15:04:05")
}

// errText переводит ошибки слоёв в понятное пользователю сообщение.
func errText(err error) string {
	switch {
	case errors.Is(err, repository.ErrNotFound):
		return "встреча не найдена"
	case errors.Is(err, service.ErrNotReady):
		return "встреча ещё не обработана, проверьте status"
	case errors.Is(err, service.ErrNotFailed):
		return "повторный запуск возможен только для неуспешной задачи"
	default:
		return err.Error()
	}
}
