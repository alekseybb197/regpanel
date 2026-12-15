# Тестирование

## Уровни

| Уровень | Где | Что проверяет | Запуск |
|---|---|---|---|
| Юнит | `internal/*/…_test.go` | парсер YAML (+fuzz), конфигурация, слияние, `${ENV}`, PBKDF2, watcher; клиент реестра во всех режимах аутентификации, пагинация, проверка digest, экспорт/импорт (OCI layout, `docker save`, gzip, symlink-дедупликация, вредоносные архивы), удаление тега/манифеста и ответ `405` при выключенном удалении; провайдерский Container API на фейке (каталог/теги/удаление/cleanup/GC, резолв имя→id, повтор после `401`, IAM-кеш и refresh); HTTP API, CSRF, Basic auth, лимит попыток, коды ошибок, hot-reload листенера с откатом, TLS; MCP (JSON-RPC + fuzz, инструменты, двухэтапное подтверждение, `readOnly`/белые списки, импорт/экспорт архивов в песочнице `filesDir`, stdio и HTTP-транспорты, Bearer/Basic, `Origin`, hot-reload); CLI | `make test` |
| Стенд (e2e) | `test/e2e`, `test/stand` | настоящий `registry:2`, реестр с htpasswd, regpanel сайдкаром в контейнере с HTTPS и Basic auth, hot-reload через bind mount, совместимость с `docker push/pull/load/run` | `make e2e` |

Юнит-тесты не требуют Docker и сети: реестр эмулирует
`internal/registry/registrytest` (in-memory реализация Distribution API с Basic и
Bearer/token-сервером; провайдерский Container API — `NewContainer` там же, вместе с
фейком Identity v3).

```bash
make test                                    # go test -race ./...
make cover                                   # покрытие
go test -run='^$' -fuzz=FuzzParse -fuzztime=1m ./internal/yamlite/
go test -run='^$' -fuzz=FuzzParseMessage -fuzztime=1m ./internal/mcp/   # разбор JSON-RPC
```

## Стенд

```bash
make e2e          # поднять, прогнать, удалить
make e2e-keep     # оставить работать: https://localhost:8080 (логин stand, пароль печатается)
SKIP_DOCKER_LOAD=1 test/stand/run.sh         # без pull busybox из Docker Hub
```

Схема стенда ([`test/stand/docker-compose.yml`](../test/stand/docker-compose.yml)):

```mermaid
flowchart LR
    subgraph netns["сетевой namespace сервиса registry"]
        R["registry:2<br/>:5000"]
        P["regpanel:stand (сайдкар)<br/>HTTPS :8080, basic auth"]
        P -- "localhost:5000" --> R
    end
    RA["registry:2 + htpasswd<br/>:5001"]
    P -- "registry-auth:5000" --> RA
    H["хост: go test -tags e2e,<br/>docker push/pull/load"] --> R
    H --> RA
    H -- "https://localhost:8080" --> P
    C["test/stand/conf.d<br/>(bind mount каталога)"] -. "hot-reload" .-> P
```

Сценарий `run.sh`:

1. Генерирует случайные пароли панели и реестра, `htpasswd` (bcrypt).
2. Собирает образ `regpanel:stand` и поднимает стенд, ждёт готовности.
3. `regpanel healthcheck` внутри контейнера (distroless, без shell).
4. Go e2e-тесты (`-tags e2e`):
   - `TestE2ERegistryRoundtrip` — импорт архива `docker save`, каталог, теги, манифест
     по тегу и digest, экспорт, перенос в реестр с паролем с сохранением digest,
     отказ анонимному доступу;
   - `TestE2EMultiPlatform` — OCI layout с индексом amd64+arm64, выбор платформы,
     импорт одной платформы;
   - `TestE2EPanel` — 401 без пароля, страница, загрузка через API (403 без CSRF-заголовка),
     каталог, сводка манифеста, выгрузка образа и слоя с проверкой digest, удаление
     тега через API (403 без CSRF-заголовка, затем успех и исчезновение тега из манифеста);
   - `TestE2EPanelHotReload` — новый файл в `conf.d` добавляет реестр, битый YAML не
     ломает панель, удаление файла убирает реестр.
5. Второй реестр через панель (`/ping`).
6. Совместимость с Docker: `docker push` busybox → выгрузка через панель →
   `docker load` → `docker run`; обратная загрузка архива CLI-командой из контейнера в
   реестр с htpasswd → `docker pull` → `docker run`.

При ошибке печатаются логи всех контейнеров; стенд и секреты удаляются (кроме `KEEP=1`).

## CI

`.github/workflows/ci.yml` — на каждый PR и push в `main` (кроме изменений только в
не кодовых файлах — `docs/`, `deploy/`, `examples/`, `skills/`, `test/stand/`, `*.md`, `LICENSE`,
`.gitignore`, `.dockerignore`, шаблоны `.github`; правки самих workflow фильтром не
покрываются):

| Job | Содержимое |
|---|---|
| Lint | `gofmt`, `go vet` (включая `-tags e2e`), `staticcheck`, `govulncheck`, синтаксис `app.js` |
| Unit tests | `go test -race` на Ubuntu, покрытие в summary, 30 с fuzz парсера |
| Cross build | `goreleaser build --snapshot` — все целевые ОС/архитектуры |

`.github/workflows/release.yml` — по тегу `vX.Y.Z`: тот же CI как reusable workflow,
затем GoReleaser (бинарии, архивы, `checksums.txt`, GitHub Release с changelog) и
multi-arch образ в `ghcr.io` с SBOM, provenance и attestation.
