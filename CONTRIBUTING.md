# Участие в разработке regpanel

Спасибо за интерес к проекту! Здесь описаны процесс, стандарты кода и порядок ревью.

Проект написан на **Go 1.24 только на стандартной библиотеке** — внешних зависимостей
нет, и это осознанное решение (аудируемость, отсутствие supply-chain рисков). Любую
новую Go-зависимость предлагайте отдельно в issue: просто так они в `go.mod` не добавляются.

## Процесс разработки

Используется **feature-branch workflow** с pull request в `main`.

### 1. Сначала issue

Перед началом работы [откройте issue](https://github.com/alekseybb197/regpanel/issues)
(шаблоны в `.github/ISSUE_TEMPLATE/`) с описанием:

- бага или предлагаемой возможности;
- ожидаемого поведения;
- шагов воспроизведения — для багов, с конфигурацией `regpanel.yaml` (без секретов)
  и выводом `regpanel version`;
- для изменений HTTP API или формата конфигурации — предлагаемый дизайн эндпоинта или
  параметров YAML.

Это предотвращает дублирование и позволяет обсудить решение до написания кода.

### 2. Ветка

Ветка создаётся от `main` и называется по задаче:

```bash
git checkout main
git pull origin main
git checkout -b feature/42-copy-image-between-registries
# или
git checkout -b fix/57-abort-export-on-digest-mismatch
# или
git checkout -b docs/clarify-tls-selfsigned
```

Префиксы:

- `feature/` — новая функциональность;
- `fix/` — исправления;
- `docs/` — документация и комментарии;
- `refactor/` — рефакторинг без изменения поведения;
- `build/` — сборка, `Makefile`, Dockerfile, GoReleaser, CI;
- `test/` — тесты (`internal/*/\*_test.go`, `test/e2e/`, `test/stand/`).

Номер issue — в конце имени ветки, если issue есть.

### 3. Изменения

- Соблюдайте стиль существующего кода: `gofmt`, комментарии на русском, ошибки через
  `fmt.Errorf` с подсказкой для пользователя (например, `invalid size %q (examples: 512MiB, 10GiB)`).
- Логи — структурированные через `log/slog` (`log.Info("starting", "version", …)`).
- Пакеты и их границы описаны в [`CLAUDE.md`](CLAUDE.md) и [`docs/architecture.md`](docs/architecture.md):
  разбор аргументов — `internal/cli`, модель и валидация конфигурации — `internal/config`,
  работа с реестром — `internal/registry`, HTTP и UI — `internal/server`.
- **UI (`internal/server/web/`): никакого `innerHTML` с данными и inline-скриптов** — CSP
  строгая (`script-src 'self'`). Новые DOM-узлы создавайте через `document.createElement`.
- Меняете API или параметры YAML — синхронно правьте `docs/configuration.md`, `docs/usage.md`
  и пример `examples/regpanel.yaml`.
- Добавляйте или обновляйте тесты под каждое новое поведение.

### 4. Локальные проверки

Перед push:

```bash
make fmt      # gofmt -w cmd internal test
make lint     # gofmt -l, go vet ./... и -tags e2e, staticcheck
make test     # go test -race -count=1 ./...
make build    # бинарь в bin/regpanel (bin/ — артефакт сборки, вне git)
node --check internal/server/web/app.js   # синтаксис UI
```

Если затронуты потоки, идущие к реестру, или аутентификация к реестрам, дополнительно
прогоните стенд (Docker обязателен):

```bash
make e2e                        # registry:2 + сайдкар + реестр с htpasswd
SKIP_DOCKER_LOAD=1 make e2e     # без pull busybox из Docker Hub
```

Изменение парсера YAML (`internal/yamlite`) — fuzz-проверка:

```bash
go test -run='^$' -fuzz=FuzzParse -fuzztime=1m ./internal/yamlite/
```

Все временные файлы, рабочие скрипты и черновики — **только в `tmp/`** внутри проекта
(системная `/tmp` и любые другие папки не используются). Рабочая директория — корень
проекта.

### 5. Сообщения коммитов

[Conventional Commits](https://www.conventionalcommits.org/), один коммит — одна логическая правка:

```text
feat: копирование образа между реестрами без промежуточного файла
fix: обрывать выгрузку при несовпадении digest слоя
docs: уточнить влияние storage.delete.enabled на удаление тегов
refactor: вынести построение tar-индекса в отдельную функцию
test: стендовый тест горячего применения conf.d
build: multi-arch сборка образа в GoReleaser
```

Область в скобках уместна, когда правка локальна: `fix(server): …`, `feat(cli): …`.

Автор коммита — реальный человек (имя и email автора изменений); авторы-боты и
упоминания AI-инструментов в метаданных коммита не используются.

### 6. Pull request

```bash
git push -u origin feature/42-copy-image-between-registries
```

PR открывается в `main` по шаблону `PULL_REQUEST_TEMPLATE.md`.

**Требования к PR:**

- [ ] Описание объясняет **что** и **зачем**
- [ ] CI зелёные: Lint, Unit tests (Ubuntu + macOS), Cross build
- [ ] Тесты добавлены/обновлены для нового поведения
- [ ] `make e2e` прогнан локально, если менялись клиент реестра, экспорт/импорт или сервер
- [ ] Документация обновлена при изменении поведения (`docs/`, `README.md`, `examples/`)
- [ ] `CHANGELOG.md` дополнен в разделе `[Unreleased]` для изменений, видимых пользователю

### 7. Ревью

- Для merge нужен **1 approving review**.
- Единственный maintainer — `@alekseybb197`.
- Обязательные проверки CI включены в branch protection.
- Merge — **squash**, чтобы история `main` оставалась линейной; message squash-коммита
  начинается с `feat:` / `fix:` / … и содержит номер PR.

### Релизы

Релиз — аннотированный semver-тег `vX.Y.Z` на зелёном `main` (ставит maintainer).
Версия во всех артефактах берётся из тега; dev-сборки помечаются pre-release и
`-dirty`. Порядок выпуска и правила semver — [`docs/deployment.md`](docs/deployment.md),
раздел «Версионирование».

## Стандарты кода

### Go

- `gofmt` (CI падает на любом неотформатированном файле), `go vet`, `staticcheck`.
- Максимальная длина строки — ориентир 100 символов.
- Комментарий к экспортируемому типу или функции начинается с его имени
  (`// ExportOptions — параметры выгрузки образа.`).
- Комментарии и сообщения об ошибках — на русском.
- Имя пакета — одно слово, без подчёркиваний; файлы — по смыслу (`export.go`, `auth.go`).
- Ошибки оборачиваются через `%w`, границы пакетов — `errors.As`/`errors.Is`.
- Context — первый аргумент, `ctx` для отмены длинных операций (выгрузка, загрузка).

### Тесты

- Юнит-тесты рядом с кодом: `internal/*/\*_test.go`; стендовые — `test/e2e/` (тег `e2e`).
- Имя: `Test<Функция>_<Сценарий>` (`TestExportImage_AbortsOnDigestMismatch`).
- Реестр подменяется in-memory реализацией `internal/registry/registrytest`
  (поддерживает Basic, Bearer/token, пагинацию, `HEAD` блобов) — сеть и Docker юнит-тестам
  не нужны.
- Тесты гоняются с `-race -count=1`; ориентир покрытия нового кода — >80 %.
- Для парсера YAML сохраняйте fuzz-цели (`FuzzParse`) рабочими.

### Безопасность

Изменения, затрагивающие доступ к панели, аутентификацию к реестрам, CSRF/CSP или TLS,
требуют отдельного абзаца «Безопасность» в описании PR и пометки в `CHANGELOG.md`.
Модель угроз — [`docs/security.md`](docs/security.md).

## Чего в проекте сознательно нет

- Внешних Go-зависимостей — включая YAML-парсеры и fsnotify: свой `internal/yamlite`
  и отслеживание конфигурации по sha256.
- Удаления репозитория целиком — в Distribution API v2 такого эндпоинта нет.
- Ролей и прав пользователей — одна роль на всех, плюс `readOnly` на уровне реестра.

Предлагайте эти возможности осознанно: отказ от зависимостей — часть дизайна проекта.

## Чем помочь

- [Discussions](https://github.com/alekseybb197/regpanel/discussions) — вопросы и идеи.
- Комментарии в существующем issue — уточнения.
- Помощь с воспроизведением багов и проверкой стенда — самый ценный вклад.
- Упоминание `@alekseybb197` в PR, если правка зависла.
