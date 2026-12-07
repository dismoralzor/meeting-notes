# Умный помощник для конспектирования встреч

Сервис принимает аудиофайлы (или тестовые файлы) встреч, получает текстовую
расшифровку через speech-клиент, строит краткую выжимку через LLM-клиент,
хранит результаты в PostgreSQL и позволяет искать по материалам встреч и
задавать уточняющие вопросы.

Обработка файлов асинхронная: воркер-пул с ограничением параллелизма, статусы
задач (`created, processing, transcribed, summarized, completed, failed`),
graceful shutdown и восстановление незавершённых задач после перезапуска.

## Запуск

Нужна PostgreSQL. Быстрый способ поднять локально:

```bash
docker run -d --name meeting-notes-db -e POSTGRES_PASSWORD=postgres \
  -e POSTGRES_DB=meeting_notes -p 5432:5432 postgres:16
```

Затем:

```bash
go build ./cmd/app
# интерактивная сессия (help покажет все команды)
./app -u my-user
# или одна команда за раз
./app -u my-user load ./meeting.txt
```

Миграции применяются автоматически при старте.

## Конфигурация

Все параметры задаются флагами, переменными окружения или JSON-файлом
(`-c`/`-config` или `CONFIG`, пример - `configs/app.example.json`). Приоритет:
дефолт < файл < флаг < env.

| Параметр | Флаг | Env | По умолчанию |
|---|---|---|---|
| DSN | `-d` | `DATABASE_DSN` | `postgres://postgres:postgres@localhost:5432/meeting_notes?sslmode=disable` |
| Уровень логов | `-l` | `LOG_LEVEL` | `info` |
| Пользователь сессии | `-u` | `USER_ID` | `default-user` |
| Лимит параллельной обработки | `-w` | `WORKERS` | `4` |
| Провайдер speech-клиента | `-speech-provider` | `SPEECH_PROVIDER` | `mock` |
| Провайдер LLM-клиента | `-llm-provider` | `LLM_PROVIDER` | `mock` |
| Таймаут speech, сек | `-speech-timeout` | `SPEECH_TIMEOUT` | `30` |
| Таймаут LLM, сек | `-llm-timeout` | `LLM_TIMEOUT` | `30` |

Провайдеры `mock` - тестовый режим без внешних API: speech-клиент возвращает
содержимое загруженного `*.txt` как заранее подготовленную транскрипцию
(для прочих файлов - заготовленный текст), LLM-клиент строит выжимку из
первых предложений и отвечает заготовленным ответом с контекстом встречи.
Имя файла с подстрокой `fail` имитирует сбой speech-сервиса - удобно для
демонстрации статуса `failed` и команды `retry`.

## Команды

```
start              регистрация пользователя
user <id>          сменить пользователя сессии
load <path>        загрузить файл встречи на обработку
list               список ваших встреч
status <id>        статус обработки встречи
get <id>           полная транскрипция встречи
find <keyword>     поиск по вашим встречам
chat <id> <text>   вопрос по материалам встречи
retry <id>         повторить обработку неуспешной задачи
delete <id>        удалить встречу
```

Каждый пользователь видит только свои встречи.

## Архитектура

```
cmd/app/             точка входа, сборка зависимостей, graceful shutdown
internal/cli/        REPL и one-shot команды (тонкий адаптер)
internal/service/    бизнес-логика команд, проверки доступа
internal/worker/     воркер-пул, очередь задач, лимит параллелизма
internal/speech/     интерфейс speech-клиента + mock
internal/llm/        интерфейс LLM-клиента + mock
internal/repository/ PostgreSQL: запросы и транзакции, миграции
internal/model/      доменные сущности и статусы
internal/config/     конфигурация (флаги/env/JSON)
internal/logger/     zap, структурированные JSON-логи
```

Бизнес-логика зависит только от интерфейсов клиентов - реальные внешние API
подключаются заменой провайдера в конфигурации без изменений в коде.

## Тестирование

```bash
go test ./...          # unit-тесты (интеграционные пропускаются без БД)
TEST_DATABASE_DSN=postgres://postgres:postgres@localhost:5432/meeting_notes?sslmode=disable go test ./...
go test -race ./...    # проверка конкурентного кода
```
