# Архитектура

## Компоненты

```mermaid
flowchart LR
    subgraph Browser["Браузер"]
        UI["UI (index.html + app.js)<br/>список / сведения / контекстное меню"]
    end

    subgraph regpanel["regpanel (один процесс)"]
        direction TB
        MW["middleware:<br/>логирование → security headers →<br/>basic auth + лимит попыток → CSRF"]
        API["HTTP API /api/registries/{reg}/…"]
        STATE[("state (atomic.Pointer)<br/>cfg, клиенты реестров, пользователи")]
        CERT[("сертификат (atomic.Pointer)")]
        REG["registry.Client<br/>Basic/Bearer, пагинация,<br/>проверка digest"]
        EXP["экспорт: OCI layout + manifest.json"]
        IMP["импорт: docker save / OCI layout"]
        DEL["удаление: тег → digest → DELETE манифеста"]
        COPY["копирование: source → spool → push → PUT"]
        W["config.Watcher<br/>опрос sha256 файлов"]
        CLI["CLI-команды"]
    end

    subgraph Files["Файлы"]
        Y["*.yaml / conf.d/"]
        S["секреты, сертификаты, CA"]
    end

    R1[("Registry A")]
    R2[("Registry B")]
    T["token service"]

    UI -- "HTTP(S)" --> MW --> API
    API --> STATE
    API --> REG
    REG --> EXP
    REG --> IMP
    REG --> DEL
    REG --> COPY
    REG -- "Distribution API v2" --> R1
    REG --> R2
    COPY -- "source pull / target push" --> R1
    COPY --> R2
    REG -. "Bearer token" .-> T
    W -- "Load → Validate → Apply" --> STATE
    W --> CERT
    Y --> W
    S --> W
    CLI --> REG
```

| Пакет | Назначение |
|---|---|
| `cmd/regpanel` | точка входа |
| `internal/cli` | разбор аргументов, команды, запуск сервиса, SIGHUP, healthcheck |
| `internal/config` | модель, загрузка/слияние YAML, `${ENV}`, валидация, секреты из файлов, PBKDF2, watcher |
| `internal/yamlite` | парсер подмножества YAML и декодер в структуры (без внешних зависимостей) |
| `internal/registry` | клиент Registry API v2, аутентификация, экспорт/импорт/копирование образов, удаление тегов и манифестов |
| `internal/registry/registrytest` | in-memory реестр для тестов, генераторы архивов |
| `internal/server` | HTTP-сервер, middleware, TLS, API, встроенный UI (`web/`, `go:embed`) |
| `internal/mcp` | MCP-сервер: JSON-RPC 2.0, инструменты поверх `registry.Client`, транспорты stdio и HTTP |
| `internal/version` | версия сборки (`-ldflags -X`) |

Внешних Go-зависимостей нет — только стандартная библиотека Go 1.24
(`crypto/pbkdf2` появился в 1.24). Это упрощает аудит и исключает supply-chain риски
для компонента, который держит учётные данные реестров.

## Горячее применение конфигурации

```mermaid
sequenceDiagram
    participant FS as Файлы
    participant W as Watcher
    participant L as config.Load
    participant S as Server.Apply
    participant H as HTTP-обработчики

    loop каждые watch.interval
        W->>FS: sha256 всех YAML + секретов + сертификатов,<br/>состав каталогов
        alt отпечаток не изменился
            W-->>W: ждать
        else изменился
            W->>W: пауза interval/4 (запись могла не завершиться)
            W->>L: перечитать и провалидировать
            alt ошибка
                L-->>W: error
                W-->>W: лог, остаётся прежняя конфигурация
            else ок
                W->>S: Apply(newConfig)
                S->>S: новые клиенты реестров, пользователи, уровень лога
                S->>S: перечитать сертификат (GetCertificate — без рестарта)
                S->>H: atomic swap state
                opt изменились listen или tls.enabled
                    S->>S: graceful shutdown старого листенера
                    S->>S: новый листенер; при ошибке — откат на старый
                end
            end
        end
    end
```

Почему опрос, а не inotify: Kubernetes обновляет ConfigMap/Secret подменой симлинка
`..data`, редакторы и Ansible пишут через временный файл и `rename`, Docker bind mount
одного файла «застревает» на старом inode. Сравнение sha256 содержимого корректно во всех
этих случаях и стоит доли миллисекунды на интервал. Отпечаток при загрузке считается по
фактически прочитанным байтам, поэтому изменение, случившееся между чтением файла и
запуском watcher-а, не теряется. `SIGHUP` вызывает внеочередное перечитывание.

Текущие запросы доигрываются со старым снимком `state` — переключение атомарное, без
блокировок на горячем пути.

## Выгрузка образа

```mermaid
sequenceDiagram
    participant B as Браузер / CLI
    participant P as regpanel
    participant R as Registry

    B->>P: GET download/image?repo&ref[&platform]
    P->>R: GET manifest (Accept: OCI/Docker index+manifest)
    alt индекс
        P->>P: выбор платформы (по умолчанию linux/<arch сервера>)
        P->>R: GET manifest по digest
    end
    Note over P: ошибки до этого момента → JSON 4xx/5xx
    P-->>B: 200, Content-Disposition: *.tar
    P->>R: GET config blob
    P-->>B: oci-layout, index.json, manifest.json, манифест, конфигурация
    loop слои
        P->>R: GET blob (поток)
        P-->>B: tar-запись; digest и размер проверяются на лету
    end
    Note over P,B: при несовпадении digest соединение обрывается<br/>(http.ErrAbortHandler) — клиент не получит «успешный» битый файл
```

Архив одновременно является OCI Image Layout (`index.json`, `oci-layout`, `blobs/`) и
архивом формата `docker save` (`manifest.json` с путями в `blobs/`) — так его понимают
`docker load` (включая Docker < 25), `podman load`, `skopeo`, `crane`, containerd.
Слои пишутся как есть (сжатыми), без перепаковки.

## Загрузка образа

1. Тело запроса потоково пишется во временный файл с лимитом `maxUploadSize`.
2. `.tar.gz` распаковывается во временный `.tar` (лимит распаковки — 4×`maxUploadSize`).
3. Строится индекс tar-архива «имя → смещение» без извлечения на диск; поддерживаются
   symlink/hardlink (классический `docker save` дедуплицирует слои симлинками),
   записи с `..` и абсолютными путями отвергаются.
4. Формат:
   - `index.json` → OCI layout: манифесты и блобы загружаются как есть, digest сохраняется
     бит-в-бит; для multi-platform индекса загружаются все платформы, при неполном
     индексе (типично для `docker save` из containerd-хранилища) — единственная
     имеющаяся платформа или указанная явно.
   - `manifest.json` → классический `docker save`: строится OCI-манифест, тип слоя
     определяется по сигнатуре (gzip/zstd/tar), для несжатых слоёв digest сверяется
     с `rootfs.diff_ids`.
5. Каждый блоб: `HEAD` (есть — пропуск) → `POST /blobs/uploads/` → монолитный
   `PUT ?digest=`. Реестр сам проверяет digest.
6. `PUT` манифеста под тегом; сверяется `Docker-Content-Digest`.

## Копирование между реестрами

`registry.CopyImage` переносит образ из реестра-источника в реестр-приёмник
напрямую, без промежуточного архива: источник и приёмник — два клиента
`registry.Client` из одного `state`. Структура повторяет `importer.pushTree`, но
источником служит не tar-архив:

1. `GET` манифеста источника по тегу или digest.
2. Индекс: для каждого дочернего дескриптора рекурсивно переносится манифест
   (в приёмнике — под своим digest), затем индекс — под целевым тегом. С
   `--platform` берётся единственный дочерний манифест и кладётся под целевой тег
   (индекс не переносится).
3. Образ: для `config` и `layers` — `HEAD` в приёмнике (есть — пропуск, иначе
   `GET` из источника во временный файл, `POST`+`PUT ?digest=` в приёмник).
4. `PUT` манифеста; digest сохраняется бит-в-бит (`PutManifest` сверяет
   `Docker-Content-Digest`).

Почему промежуточный файл: `GetBlob` отдаёт не seekable поток (с проверкой
digest/size на EOF), а `PushBlob` требует `ReaderAt` для повтора запроса после
`401`. Поэтому блоб спуливается в temp-файл (каталог `server.tempDir`) и
отдаётся через `io.NewSectionReader`. Внешние слои
(`foreign`/`nondistributable`), которых нет в источнике, пропускаются. Целевой
реестр с `readOnly: true` запрещает копирование; копирование в тот же реестр —
это перетегирование (все блобы пропускаются, копируются только манифесты).

### Импорт из внешних реестров (`pull`)

`registry.CopyImage` переиспользуется как есть: источник — разовый
`registry.Client`, построенный прямо из ссылки, введённой пользователем (не из
конфигурации). Ссылка нормализуется `registry.ParseImageSource` по правилам
Docker: краткое имя (`nginx`) → `docker.io/library/nginx`, первая компонента с
`.`, `:` или `localhost` — хост, иначе docker.io; `docker.io` как API-хост —
`registry-1.docker.io`. Сам адрес проверяется `HostGuard` (SSRF — см.
`docs/security.md`): запрещены внутренние адреса, контроль повторяется при
коннекте по резолвнутому IP, исключения — `server.externalRegistries.allowedHosts`.
Учётные данные источника (Basic, токен, `insecure`) передаются разово в JSON-теле
запроса (API/CLI) и нигде не сохраняются; ошибки внешнего реестра наружу не
пробрасываются напрямую — `401` отдаётся как `502`, прочее как `400`.

### Прогресс копирования и импорта

Общая `streamCopy` (`internal/server/handlers.go`) для `copy` и `pull` выбирает
режим по заголовку `Accept: application/x-ndjson`. Без него — прежний единый
JSON-ответ (curl/CLI/старый UI). С ним — `200` и поток NDJSON: `registry.CopyImage`
выполняется в горутине, её `Progress func(ProgressEvent)` пишет события
`{"stage":"manifest|blob|skip",…}` с `Flush()` после каждой строки, финал —
`{"stage":"done","result":{…CopyResult…}}` или `{"stage":"error","error":"…"}`.
Ошибки валидации (до начала стрима) возвращаются обычными кодами. Отмена
клиентом (браузерный `AbortController`, закрытие вкладки) закрывает соединение →
`r.Context().Done()` → `CopyImage` прерывается; горутина дожидается завершения.
Процента нет (общий размер слоёв неизвестен до обхода индекса) — UI показывает
счётчики блобов, объём и таймер. `WriteTimeout` у сервера не выставлен
намеренно.

## Аутентификация к реестрам

Клиент реагирует на `401` по заголовку `WWW-Authenticate`:

- `Basic` — повтор с `username/password`, схема запоминается;
- `Bearer realm,service,scope` — запрос токена у `realm` с нужным scope
  (`registry:catalog:*`, `repository:<repo>:pull`, `repository:<repo>:pull,push`,
  `repository:<repo>:pull,delete`), кеш токенов по scope с учётом `expires_in`;
- статический `token` из конфигурации — сразу `Authorization: Bearer`.

Тело запросов воспроизводимо (фабрика `io.Reader`), поэтому повтор после 401 корректен
и для загрузки больших слоёв.

## Провайдерский Container API

У ряда провайдеров (напр. Selectel) Docker Registry API v2 не отдаёт каталог; вместо
него есть собственный Container API. В `internal/registry` это композиция, а не
замена клиента: в `registry.Client` — необязательный backend `catalog
catalogBackend` (интерфейс: `Ping`, `Catalog`, `Tags`, `DeleteManifest`,
`DeleteTag`, `Cleanup`, `GarbageCollect`). При `nil` клиент работает как чистый v2;
потребители (`internal/server/handlers.go`, `internal/cli/cli.go`) продолжают держать
`*registry.Client` и не знают о backend. Ветвление — внутри методов клиента, после
общих проверок `ReadOnly`/`Validate*`; манифесты и блобы всегда идут через v2
(`container.go` не трогает их).

- `container.go` — клиент провайдерского API: резолв имени/id реестра в id (кеш),
  мягкий разбор форматов ответов, префикс имён репозиториев (`repoPrefix`), запросы
  с заголовком `X-Auth-Token`; при `401` токен сбрасывается и запрос повторяется
  один раз. Имя репозитория — единый path-параметр провайдера, поэтому `repoPath`
  кодирует слэш как `%2F` (иначе маршрут разбивается и приходит `404`). Теги
  читаются из списка образов (`…/images`); при пустом ответе или `404` (Helm-чарты,
  репозитории без образов) — из `…/tags` (v1), единственного пути для чартов.
  Ошибки — обычный `*registry.Error`; отсутствие backend —
  `ErrContainerAPIUnsupported` (наружу HTTP `400`), повторный запуск GC —
  `ErrGCInProgress` (наружу `409`).
- `iam.go` — источник IAM-токена OpenStack Identity v3: password-auth с project
  scope, токен из заголовка `X-Subject-Token`, TTL из `expires_at` (иначе 24 ч),
  обновление за 5 минут до истечения, кеш в `atomic.Pointer`, сброс по `Invalidate`.
  Альтернативы — статический `token`/`tokenFile` из `registries[].containerAPI`.

Панель добавляет к реестрам с backend два эндпоинта (`POST …/cleanup` — пакетное
удаление ссылок, `POST …/gc` — запуск сборки мусора провайдера) и пункт контекстного
меню репозитория «Сборка мусора…»; CLI — команды `cleanup` и `gc`. `Ping` для таких
реестров проверяет доступность провайдера, а не Docker-учёток реестра.

## MCP

`internal/mcp` — реализация MCP без внешних зависимостей: ручной JSON-RPC 2.0
(`jsonrpc.go`, fuzz на разбор), прикладной слой `App` (`app.go`: выбор реестра,
белые списки, `readOnly`, аудит, санитизация данных реестра), набор инструментов
(`tools.go`) и **два транспорта** над одним `Server` (`server.go`):

- `stdio.go` — `regpanel mcp`: построчное чтение stdin (лимит сообщения), отдельная
  горутина-писатель, async-уведомления `notifications/tools/list_changed`;
- `httptransport.go` — stateless `POST /mcp`: Bearer-токены агентов (`auth.go`) или
  Basic панели, проверка `Origin` против `Host`, собственный лимитер неудачных
  попыток, `202` на уведомление. Эндпоинт монтируется в `server.routes()` **вне**
  цепочки Basic-auth и CSRF панели (у агента своя аутентификация), но под security
  headers и логированием.

Инструменты вызывают `registry.Client` напрямую — без CLI-подпроцессов и
самообращений по HTTP — поэтому наследуют всю логику реестров, включая
`containerAPI`. Мутации двухэтапные (`confirm_digest` сверяется с фактическим
digest), секреты в вывод не попадают, а изменения `mcp.*` применяются на лету:
HTTP-обработчик читает снимок `state` на каждый запрос, stdio-транспорт подменяет
`atomic.Pointer[Snapshot]` и шлёт `tools/list_changed`. Подробности —
`docs/mcp.md`.
