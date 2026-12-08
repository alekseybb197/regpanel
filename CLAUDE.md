# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Проект

Go 1.24, без внешних зависимостей (только стандартная библиотека — `crypto/pbkdf2`
появился в 1.24). Веб-панель и CLI для Docker Registry (Distribution API v2 / OCI
Distribution Spec). Один статический бинарь: терминальная утилита и сервис
(самостоятельно или сайдкаром рядом с реестром). Точка входа `cmd/regpanel`,
код в `internal/`, UI встроен через `go:embed`. Архитектура — `docs/architecture.md`,
все параметры YAML — `docs/configuration.md`, развёртывание — `docs/deployment.md`,
HTTP API и интерфейс — `docs/usage.md`.

## Команды

- `make build` — бинарь в `bin/regpanel` (ldflags подставляют версию/коммит/дату);
  `bin/` — артефакт сборки, в git не попадает (`.gitignore`).
- `make test` — юнит-тесты с `-race -count=1`.
- `make cover` — покрытие в `coverage.out` (в git не попадает).
- `make lint` — строгий `gofmt -l` (падает при любом неотформатированном файле),
  `go vet ./...` и `go vet -tags e2e ./...`, `staticcheck`.
- `make fmt` — `gofmt -w cmd internal test`.
- `make e2e` — стенд (docker compose) и стендовые тесты; `make e2e-keep` оставляет
  стенд работать.
- `make run` — запуск с `examples/regpanel.yaml`.
- `make docker`, `make snapshot`, `make clean`.

Отдельные проверки:

```bash
go test -race -run TestName ./internal/server/        # один тест
go test -run='^$' -fuzz=FuzzParse -fuzztime=1m ./internal/yamlite/   # fuzz парсера
node --check internal/server/web/app.js               # синтаксис UI (как в CI)
SKIP_DOCKER_LOAD=1 test/stand/run.sh                  # e2e без pull busybox из Docker Hub
```

CI (`.github/workflows/ci.yml`): Lint (gofmt, go vet с `-tags e2e`, staticcheck,
govulncheck, синтаксис `app.js`), Unit tests (Ubuntu + macOS, fuzz), Cross build
(goreleaser snapshot). Не запускается при изменениях только в не кодовых файлах
(`docs/`, `deploy/`, `examples/`, `test/stand/`, `*.md`, шаблоны `.github`). Релиз —
по тегу `vX.Y.Z` (`.github/workflows/release.yml`).

## Архитектура (big picture)

Поток: `cmd/regpanel` → `internal/cli.Run` разбирает флаги/команды и либо запускает
сервис (`serve`), либо выполняет одну операцию с реестром.

Пакеты:

| Пакет | Назначение |
|---|---|
| `cmd/regpanel` | `main`, делегирует в `cli.Run` |
| `internal/cli` | разбор аргументов, команды, запуск сервиса, SIGHUP, healthcheck |
| `internal/config` | модель, загрузка/слияние YAML, `${ENV}`, валидация, секреты из файлов, PBKDF2, watcher |
| `internal/yamlite` | собственный парсер подмножества YAML и декодер в структуры |
| `internal/registry` | клиент Registry API v2, аутентификация, экспорт/импорт/копирование образов |
| `internal/registry/registrytest` | in-memory реестр для тестов, генераторы архивов |
| `internal/server` | HTTP-сервер, middleware, TLS, API, встроенный UI (`web/`, `go:embed`) |
| `internal/version` | версия сборки (`-ldflags -X`) |

Ключевые механизмы, которые не видны из одного файла:

- **Горячее применение конфигурации.** `Server` хранит снимок `state` в
  `atomic.Pointer`; запросы читают `s.st.Load()` без блокировок. `config.Watcher`
  опрашивает sha256 содержимого файлов (не inotify — надёжно для rename/
  symlink-ротации ConfigMap и bind-mount), на изменение перечитывает и вызывает
  `Server.Apply`, который атомарно подменяет state, перечитывает сертификат
  (`GetCertificate`, без рестарта) и перезапускает листенер только при изменении
  `listen`/`tls.enabled` — с откатом на старое состояние при ошибке. `SIGHUP`
  форсирует перечитывание. Невалидная конфигурация не ломает работающий сервис.
- **Экспорт образа** (`internal/registry/export.go`) даёт `.tar`, одновременно
  являющийся OCI Image Layout и архивом `docker save`. Слои пишутся как есть
  (сжатыми), digest и размер проверяются на лету; при несовпадении соединение
  обрывается через `http.ErrAbortHandler`. Для multi-arch — выбор платформы
  (по умолчанию — платформа хоста).
- **Импорт образа** (`internal/registry/import.go`) строит индекс tar «имя →
  смещение» без извлечения на диск, поддерживает symlink/hardlink (дедупликация
  слоёв в `docker save`) и отвергает записи с `..`/абсолютными путями. Понимает
  `index.json` (OCI layout) и `manifest.json` (docker save); блобы дедуплицируются
  через `HEAD` перед загрузкой.
- **Удаление тега/манифеста** (`DeleteTag`/`DeleteManifest` в
  `internal/registry/client.go`, `handleDeleteTag`/`handleDeleteManifest` в
  `internal/server/handlers.go`, `cmdDelete` в `internal/cli/cli.go`). Универсальный
  путь для `registry:2` и `zot`: тег резолвится в digest через `HEAD`, затем
  `DELETE` манифеста по digest (scope `repository:<repo>:pull,delete`). Полного
  удаления репозитория нет — в Distribution API v2 такого эндпоинта нет. `405` от
  реестра оборачивается подсказкой про `storage.delete.enabled`. При
  `readOnly: true` операция запрещена на стороне панели; диск освобождает GC реестра.
- **Копирование между реестрами** (`internal/registry/copy.go`, `handleCopy` в
  `internal/server/handlers.go`, `cmdCopy` в `internal/cli/cli.go`). Source и
  target — два `registry.Client` из одного state; структура повторяет
  `importer.pushTree`, но источником служит второй клиент. `GetBlob` не seekable,
  а `PushBlob` требует `ReaderAt`, поэтому блоб спуливается в temp-файл
  (`server.tempDir`) и отдаётся через `io.NewSectionReader`; уже существующие в
  приёмнике блобы пропускаются через `BlobExists`. Multi-arch индекс переносится
  целиком (дочерние манифесты — под своими digest), с `Platform` — один манифест
  под целевым тегом. `readOnly` у приёмника → `ErrReadOnly`; копирование в тот же
  реестр = перетегирование.
- **Аутентификация к реестрам** (`internal/registry/auth.go`) реагирует на `401`
  по `WWW-Authenticate`: Basic (запоминание схемы), Bearer (запрос токена у `realm`
  с нужным scope, кеш по scope с учётом `expires_in`), статический `token`. Тела
  запросов воспроизводимы (фабрика `io.Reader`), поэтому повтор после 401 корректен
  и для больших слоёв.
- **Middleware-цепочка** (`internal/server/handlers.go`): logging → security
  headers (CSP) → Basic auth + лимит неудачных попыток → CSRF. Изменяющие запросы
  обязаны нести заголовок `X-Regpanel-Request: 1`; дополнительно проверяются
  `Sec-Fetch-Site` и `Origin`. Ошибки аутентификации реестра отдаются как `502`,
  чтобы браузер не принял их за запрос пароля панели.

## Правила репозитория (обязательно)

- **Временные файлы.** Все временные файлы, все инструментальные скрипты, все
  рабочие планы и прочие технические данные размещаются только внутри папки `tmp/`
  в рабочей директории проекта. Корневую или любую иную папку — даже с именем `tmp`
  (в частности системную `/tmp`) — использовать запрещено.
- **Рабочая директория.** Агент не меняет рабочую директорию исполнения: всегда
  только корень проекта, все ресурсы вызываются относительным путём от рабочей
  папки проекта.
- **Коммиты.** Никогда не делать коммит самостоятельно — только подготавливать
  его (изменения и текст сообщения); коммиты и push выполняет пользователь.
- **Python.** Любой создаваемый или запускаемый скрипт Python исполняется только
  из локального виртуального окружения `venv/` (активация — `source venv/bin/activate`
  либо прямой вызов `venv/bin/python`).
- **Python-компоненты.** Все необходимые Python-компоненты устанавливаются только в
  локальное окружение `venv/`. После любого изменения `venv/` сохранять снимок
  в `requirements.txt` (`venv/bin/pip freeze > requirements.txt`).
- **Язык.** Все диалоги, документация, комментарии в коде и сам этот `CLAUDE.md`
  ведутся на русском языке.
- **История.** Все правки фиксируются в `CHANGELOG.md`, чтобы вести историю
  разработки (раздел `[Unreleased]`).
- Новые внешние Go-зависимости — только по явному согласованию (сейчас зависимостей
  нет, это осознанное решение ради аудита и защиты от supply-chain рисков).
- UI: никакого `innerHTML` с данными и inline-скриптов (строгий CSP).

## Переменные окружения CLI

`REGPANEL_CONFIG` (список путей через `:`), `REGPANEL_URL`, `REGPANEL_USERNAME`,
`REGPANEL_PASSWORD` — для разового реестра без файла конфигурации;
`REGPANEL_HEALTHCHECK_URL` — для команды `healthcheck`.
