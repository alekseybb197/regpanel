# Changelog

Формат — [Keep a Changelog](https://keepachangelog.com/ru/1.1.0/), версии — [SemVer](https://semver.org/lang/ru/).

## [Unreleased]

### Добавлено

- Корневое `README.md` переведено на английский по умолчанию; русская и китайская
  версии — `README.ru.md` и `README.zh.md`, переключатель языков в шапке каждой.
  В английский/русский текст добавлены разделы про импорт из внешних реестров
  (`pull`) и NDJSON-прогресс, ранее описанные только в русской версии.

- Веб-панель для Docker Registry (Distribution API v2): каталог, теги, манифесты
  (образы, multi-platform индексы, OCI-артефакты, schema1 — просмотр), конфигурация,
  слои, история сборки.
- Выгрузка образа (`.tar`, совместим с `docker load` и OCI Image Layout) с выбором
  платформы, манифеста, слоя, конфигурации; проверка digest и размера на лету.
- Загрузка образа из архива `docker save` / OCI layout (`.tar`, `.tar.gz`) с
  дедупликацией блобов; веб и CLI.
- Удаление элементов каталога: удаление тега (резолвится в digest через `HEAD`, работает
  для `registry:2` и `zot`) и удаление манифеста по digest. Веб (контекстное меню с
  подтверждением), CLI (`delete <repo:tag|repo@digest>`, с подтверждением или `-y`) и
  HTTP API (`DELETE /api/registries/{reg}/tag`, `/manifest`). При `405` от реестра
  выводится подсказка о включении `storage.delete.enabled` /
  `REGISTRY_STORAGE_DELETE_ENABLED=true`. Освобождение диска — задачей сборки мусора
  реестра.
- Копирование образа между подключёнными реестрами без промежуточного файла:
  серверное копирование на стороне панели с сохранением digest, multi-platform
  индекс целиком или одна платформа (`--platform`). Веб (контекстное меню тега →
  «Копировать в другой реестр…»), CLI (`copy <src-ref> <dst-repo:tag> --to <реестр>`,
  `--json`) и HTTP API (`POST /api/registries/{reg}/copy`); уже имеющиеся в приёмнике
  блобы пропускаются, копирование внутри одного реестра работает как перетегирование.
- Несколько реестров; Basic/Bearer аутентификация к реестрам, CA, `readOnly`.
- Импорт образа из внешнего реестра, не описанного в конфигурации (Docker Hub,
  ghcr.io, quay.io, приватный с логином/паролем или токеном): краткие имена Docker Hub
  (`nginx` → `docker.io/library/nginx`), разовые учётные данные, которые нигде не
  сохраняются. Веб (кнопка в шапке и пункт контекстного меню «Импорт из внешнего
  реестра…»), CLI (`pull <ссылка> <dst-repo:tag> --to <реестр>`, `--json`) и HTTP API
  (`POST /api/registries/{reg}/pull`). Защита от SSRF (`HostGuard`): запрещены
  loopback, приватные и link-local адреса — и при проверке URL, и при каждом коннекте
  по резолвнутому IP (защита от DNS-rebinding); исключения —
  `server.externalRegistries.allowedHosts`, полное разрешение внутренних адресов —
  `allowPrivate`, отключение функции — `enabled: false`.
- Прогресс копирования и импорта в веб-панели: живая лента (загруженные и уже
  имевшиеся блобы, объём, время) и отмена операции (кнопка «Отменить» / `Esc`
  прерывают запрос, сервер останавливает `CopyImage` по контексту). Реализовано
  стримингом событий NDJSON: `POST /api/registries/{reg}/copy` и `/pull` с
  заголовком `Accept: application/x-ndjson` отдают поток
  `{"stage":"manifest|blob|skip",…}` и финал `done`/`error`; без заголовка —
  прежний единый JSON-ответ (обратная совместимость). Общий `streamCopy` в
  `internal/server/handlers.go`.
- CLI: глобальные флаги (`-c/--config`, `-r/--registry`, `--url`, `--json`,
  `--insecure`) принимаются и после имени команды
  (`regpanel pull … --to zot --config regpanel.yaml`); послекомандное значение
  перекрывает предкомандное, несколько `-c` складываются; исключение — собственный
  `--url` команды `healthcheck`.
- CLI: `serve`, `registries`, `repos`, `tags`, `manifest`, `config`, `export`, `layer`,
  `import`, `copy`, `pull`, `delete`, `check-config`, `hash-password`, `healthcheck`,
  `version`.
- Конфигурация в YAML (файлы и каталоги, слияние, `${ENV}`), горячее применение
  изменений с откатом, SIGHUP.
- Доступ к панели: localhost по умолчанию, HTTP Basic (пароль, файл, PBKDF2),
  лимит неудачных входов, CSRF-защита, CSP; HTTP/HTTPS с собственным или
  самоподписанным сертификатом.
- Интерфейс: светлая/тёмная тема, панели списка и сведений, контекстное меню,
  клавиатурная навигация.
- Юнит-тесты, fuzz-тест парсера YAML, стенд в docker compose (registry:2 + сайдкар +
  htpasswd) со стендовыми тестами и проверкой совместимости с Docker.
- GitHub Actions: CI на PR, релиз по тегу (GoReleaser, multi-arch образ в ghcr.io с
  SBOM и attestation).
- Документация: архитектура, конфигурация, развёртывание (systemd, Docker, Compose,
  Kubernetes), безопасность, тестирование, перенос в GitHub.
- Шаблоны GitHub: `CONTRIBUTING.md` (процесс, стандарты Go, локальные проверки, ревью),
  `.github/PULL_REQUEST_TEMPLATE.md` (чек-лист с обязательными `make`-целями и отметкой
  затронутых пакетов), `.github/ISSUE_TEMPLATE/bug_report.md` и `feature_request.md`
  (реестр, конфигурация, версии, отсутствие внешних зависимостей).

### Изменено

- В нижней строке панели версия regpanel перенесена в левый угол (моноширинным
  шрифтом), имя пользователя — вправо; версия берётся из `/api/info` (`vX.Y.Z` из тега).
  Обновлён раздел «Интерфейс» в `docs/usage.md`.
- Бинарь по умолчанию собирается в `bin/regpanel` вместо `tmp/regpanel`: `tmp/` —
  рабочие файлы агента и не входит в проект, а `bin/` — артефакт сборки, добавлен в
  `.gitignore` и `.dockerignore`. `make clean` чистит `bin/` и `dist/`, `go build -o`
  создаёт директорию сам. `make cover` пишет `coverage.out` в корень проекта (а не в
  отсутствующий на свежем клоне `tmp/`) — как в CI; файл уже в `.gitignore`.
- Версионирование сборки закреплено за semver: источник версии — аннотированный тег
  `vX.Y.Z` (`git describe --tags --dirty --match 'v*.*.*'` в Makefile, `v{{ .Version }}`
  в ldflags GoReleaser). Точно на теге версия — `vX.Y.Z`, после тега — pre-release
  `vX.Y.Z-N-g<sha>`, при незакоммиченных правках — суффикс `-dirty`; пока тегов нет —
  `v0.0.0`. Вывод `regpanel version` вместо SHA вроде `b986d10-dirty` показывает semver;
  те же значения попадают в архивы GoReleaser и контейнерный образ. Добавлен раздел
  «Версионирование» в `docs/deployment.md` и порядок выпуска релиза.
- Job `Stand tests` удалён из CI — стендовые проверки остаются только локальными
  (`make e2e`).
- Unit-тесты в CI больше не запускаются на `macos-latest` — только `ubuntu-latest`.
  macOS-раннер нестабилен (гоны `go test -race` периодически падают/зависают без
  отношения к коду), из-за чего блокировал слияние PR. Матрица ОС убрана, лишние
  условия `if: matrix.os` сняты.
- CI не запускается, если PR/push в `main` меняет только не кодовые файлы
  (`docs/`, `deploy/`, `examples/`, `test/stand/`, `*.md`, `LICENSE`,
  `.gitignore`, `.dockerignore`, шаблоны `.github`) — `paths-ignore` в триггерах.
  Правки самих workflow фильтром не покрываются: CI их проверяет.
- `readOnly: true` теперь запрещает не только загрузку, но и удаление образов
  (реестр к операции не обращается вовсе).
- Настроено рабочее окружение разработки: локальное виртуальное окружение `venv/`,
  снимок Python-зависимостей в `requirements.txt`.
- Уточнены правила работы агента в `CLAUDE.md`: временные файлы и скрипты — только
  в `tmp/` проекта, фиксированная рабочая директория, подготовка коммитов без
  самостоятельного коммита, Python только из `venv/` с обновлением
  `requirements.txt`, русский язык документации, ведение истории в `CHANGELOG.md`.
- Документ `docs/github-migration.md` вынесен за пределы репозитория как
  внутренний/временный; ссылка на него убрана из `README.md`.
- В «Быстрый старт» `README.md` добавлен пример запуска реестра zot
  (`ghcr.io/project-zot/zot-*:latest`) рядом с `registry:2`; запуск `registry:2`
  теперь с `-e REGISTRY_STORAGE_DELETE_ENABLED=true`, чтобы удаление работало из
  панели, и опубликован на :5001 (порт 5000 часто занят) — то же в
  `examples/regpanel.yaml` и `deploy/compose`. Добавлена команда освобождения диска
  `docker exec registry registry garbage-collect /etc/docker/registry/config.yml`.
- В `.gitignore` добавлены файлы `.DS_Store`.
