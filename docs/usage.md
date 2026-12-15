# Работа с панелью и HTTP API

## Интерфейс

```text
┌ regpanel ● [реестр ▾] [ фильтр ……………… ]                  ↻  ⇪  ⬇☁  ◐ ┐
├──────────────────────┬──────────────────────────────────────────────────┤
│ РЕПОЗИТОРИИ      42  │ реестр / team/api                                │
│ ▾ team/api        7  │ team/api:1.4.2                                   │
│   # latest           │ [Скачать образ] [Скачать манифест] [pull] [digest]│
│   # 1.4.2   ◀────────│ Обзор | Манифест | Конфигурация                  │
│ ▸ team/web           │ Digest, тип, платформа, Entrypoint/Cmd, порты…   │
│                      │ Платформы (для индекса) / Метки / Слои / История │
└──────────────────────┴──────────────────────────────────────────────────┘
 v0.0.2 · 42 репозиториев · пользователь: admin
```

- **Нижняя строка** — слева версия regpanel (из тега `vX.Y.Z`, см.
  [`deployment.md`](deployment.md#версионирование)), в центре состояние загрузки каталога,
  справа имя пользователя (при включённом Basic auth).
- **Значок вкладки** — `/static/favicon.svg`; тот же знак слева от заголовка в шапке.

- **Левая панель** — каталог; щелчок по репозиторию раскрывает теги (`latest` сверху,
  дальше — по убыванию с учётом чисел: `1.10` > `1.9`).
- **Правая панель** — сведения о выбранном теге: для образа — параметры запуска,
  переменные, метки, слои, история; для multi-platform индекса — платформы
  (двойной щелчок открывает манифест платформы, ссылка «← к индексу» возвращает).
- **Правая кнопка мыши** на репозитории, теге, платформе, слое — операции:

| Объект | Операции |
|---|---|
| репозиторий | показать/обновить теги, загрузить образ сюда, копировать имя / pull-адрес; для реестров с Container API — сборка мусора |
| тег | открыть, скачать образ (.tar), скачать манифест, копировать pull-команду / digest, загрузить образ с этим тегом, копировать в другой реестр, удалить тег |
| платформа | открыть манифест, скачать образ этой платформы, скачать манифест, копировать digest / pull, удалить манифест |
| слой / конфигурация | скачать блоб, копировать digest |

- **Тема**: кнопка ◐ переключает «как в системе → светлая → тёмная»; выбор хранится в
  браузере. Ширина левой панели меняется перетаскиванием разделителя (или ←/→ на нём).
- **Язык**: кнопка EN/RU/中 в шапке переключает язык интерфейса; выбор хранится в
  браузере и имеет приоритет над `ui.language` из конфигурации. Без выбора в браузере
  применяется `ui.language` (по умолчанию `en`). Поддерживаются английский, русский и
  китайский; сообщения ошибок реестров и API не переводятся (единый источник с CLI).

Горячие клавиши: `/` — фильтр, `R` — обновить каталог, `U` — загрузить образ,
`I` — импорт из внешнего реестра,
`↑/↓` — по списку, `→/←` — раскрыть/свернуть, `Enter` — открыть,
`Shift+F10` или клавиша меню — контекстное меню, `Esc` — закрыть меню.

Фильтр ищет по имени репозитория и по уже загруженным тегам.
Списки более 3000 строк усечены — уточните фильтр.

### Загрузка образа

Кнопка ⇪ (или меню репозитория/тега). Принимается архив:

```bash
docker save myapp:1.0 -o myapp.tar               # классический или OCI (Docker ≥ 25)
docker save myapp:1.0 | gzip > myapp.tar.gz
skopeo copy docker-daemon:myapp:1.0 oci-archive:myapp.tar
regpanel export team/api:1.0 -o api.tar          # архив, выгруженный панелью
```

«Образ в архиве» — если в архиве несколько образов (`app:1.0` или полное имя).
«Платформа» — загрузить одну платформу из multi-platform архива.

### Копирование образа между реестрами

В контекстном меню тега — «Копировать в другой реестр…». Копирование выполняется
на стороне панели: блобы читаются из реестра-источника и загружаются в
реестр-приёмник, digest манифеста сохраняется бит-в-бит. Уже имеющиеся в приёмнике
блобы пропускаются (`HEAD` перед загрузкой), поэтому повторное копирование и
перетегирование внутри одного реестра почти не тратят трафик.

В диалоге задаются реестр-приёмник, целевые `repo`/`tag` и, при необходимости,
платформа. По умолчанию многоплатформенный индекс переносится целиком; если указана
платформа (`linux/arm64`), под целевым тегом окажется только манифест этой платформы.
Источником можно указать и digest (`repo@sha256:…`), но тогда целевой тег обязателен.

Из CLI — команда `copy`; источник берётся из `-r`/`--url`, приёмник — из `--to`:

```bash
regpanel -r staging copy team/api:1.4.2 team/api:1.4.2 --to prod
regpanel -r staging copy team/api:multi team/api:arm64 --to prod --platform linux/arm64
```

Требования: у реестра-приёмника не должно быть `readOnly: true`; права на
`push` в целевой репозиторий.

### Импорт образа из внешнего реестра

Кнопка ⬇☁ в шапке (или `I`, или пункт контекстного меню репозитория «Импорт из
внешнего реестра…») загружает образ из
реестра, не описанного в конфигурации: Docker Hub, ghcr.io, quay.io или
приватного. Источник задаётся ссылкой:

```text
nginx:1.25                          # docker.io/library/nginx:1.25 (Docker Hub)
bitnami/redis                       # docker.io/bitnami/redis:latest
ghcr.io/owner/app:1                 # реестр с доменом
registry.corp:5000/app@sha256:…     # хост с портом, по digest
https://mirror.corp/base/app:2      # полный URL
localhost:5000/app                  # loopback-хост (только через allowlist/allowPrivate)
```

Учётные данные приватного источника (пользователь/пароль или токен) вводятся в
диалоге разово и не сохраняются: клиент источника существует только на время
операции. Импорт выполняется серверно, как копирование, — digest сохраняется
бит-в-бит, блобы дедуплицируются, платформа выбирается опционально.

Во время импорта диалог показывает живую ленту прогресса (загруженные и уже
имевшиеся блобы, объём, время) и поддерживает отмену: кнопка «Отменить» или `Esc`
прерывают операцию на сервере. То же — в диалоге копирования. В CLI прогресс
печатается в stderr (кроме `-q`).

Адреса источников проверяются щитом SSRF: loopback, приватные (RFC1918/ULA) и
link-local адреса запрещены, кроме хостов из `server.externalRegistries.allowedHosts`
или при `allowPrivate: true` (см. `docs/configuration.md`). Политика отключается
целиком параметром `server.externalRegistries.enabled: false`.

Из CLI — команда `pull` (креды через флаги или `REGPANEL_SOURCE_PASSWORD`; щит
SSRF не применяется — CLI запускается оператором на своей машине):

```bash
regpanel pull nginx:1.25 team/nginx:1.25 --to main
regpanel pull ghcr.io/owner/app:1 mirror/app:1 --to main
regpanel pull mirror.corp/app@sha256:… mirror/app:pinned --to main
regpanel pull registry.corp:5000/team/app:2 team/app:2 --to main \
    --source-username dev --source-password 's3cret'
regpanel pull team/api:multi team/api:arm64 --to main --platform linux/arm64
```

Глобальные флаги (`-c/--config`, `-r/--registry`, `--url`, `--json`, `--insecure`)
принимаются как до, так и после имени команды и её аргументов
(`regpanel pull … --to zot --config regpanel.yaml`). Исключение — собственный
`--url` команды `healthcheck`. Послекомандное значение перекрывает предкомандное,
несколько `-c` складываются.

### Удаление тега и манифеста

В контекстном меню тега — «Удалить тег…», в меню платформы (для индекса) —
«Удалить манифест…». Панель запрашивает подтверждение и предупреждает, что место
на диске освобождает только сборка мусора реестра (`docker exec registry registry
garbage-collect /etc/docker/registry/config.yml` для `registry:2`, `zot gc` для
zot). Удаление по тегу сначала резолвит тег в digest (через `HEAD`), поэтому
работает одинаково для `registry:2` и `zot`.

Требования к реестру:

- `registry:2` (distribution) — включите удаление: `storage.delete.enabled: true`
  в конфигурации или `REGISTRY_STORAGE_DELETE_ENABLED=true`. Иначе `DELETE`
  возвращает `405`, а панель покажет подсказку о настройке.
- `zot` — удаление включено по умолчанию.

Полное удаление репозитория через API реестра недоступно (в Distribution API v2 нет
такого эндпоинта) — удаляйте теги/манифесты по одному, а репозиторий исчезнет из
каталога, когда у него не останется тегов.

### Реестры с провайдерским Container API

Если у реестра настроен блок `containerAPI` (см. `docs/configuration.md`; пример —
Selectel Container Registry, где `/v2/_catalog` не реализован), просмотр (каталог,
теги, проверка подключения) и удаление идут через провайдерский API, а манифесты,
блобы и загрузка/выгрузка образов — как обычно через Docker API v2. В контекстном
меню репозитория таких реестров появляется пункт «Сборка мусора…»: панель
запрашивает подтверждение, галочка «удалить также нетегированные манифесты»
соответствует `delete-untagged` провайдера; сборка выполняется асинхронно на стороне
провайдера — панель только запускает её и сообщает об этом (повторный запуск, пока
предыдущий не завершился, возвращает «уже выполняется»).

Из CLI:

```bash
regpanel -r sel registries --ping              # ping проверяет провайдера (Container API)
regpanel -r sel cleanup team/app v1 v2 ghost -y   # пакетное удаление ссылок: сводка удалено/ошибок
regpanel -r sel gc --untagged -y               # запустить сборку мусора (в т.ч. нетегированные)
```

Удаление тега/манифеста в UI и команда `delete` работают без изменений — клиент сам
выбирает путь (Container API, если настроен). Место на диске у провайдера освобождает
его сборка мусора (см. выше), а не панель.

Имя репозитория передаётся провайдеру как единый path-параметр: слэш внутри имени
(`charts/xkdp-hb`) кодируется как `%2F`, иначе маршрут разбивается на лишние сегменты
и провайдер отвечает `404`. Теги берутся из списка образов (`…/images`); если там
пусто или репозиторий содержит Helm-чарты, панель запрашивает теги напрямую
(`GET /v1/…/repositories/{name}/tags`) — этот путь работает для любого типа
репозитория. Для смешанных репозиториев показываются теги образов.

### MCP для AI-агентов

Панель умеет работать как MCP-сервер (Model Context Protocol): агент получает
каталог и операции с реестром инструментами, а не через CLI-подпроцессы. Два
транспорта:

- **stdio** — `regpanel mcp`: агент сам запускает процесс и обменивается JSON-RPC
  по stdin/stdout (журнал — в stderr). Подходит для [CC], Cursor и подобных.
- **HTTP** — `POST /mcp` у уже запущенной панели (включить `mcp.enabled: true`);
  stateless, один JSON-ответ на запрос, `202 Accepted` на уведомление.

Настройка агента и таблица инструментов — `docs/mcp.md`. Ключевые ограничения:
`mcp.readOnly` (по умолчанию `true`) оставляет только чтение; `mcp.tools` и
`mcp.registries` — белые списки; двухэтапное подтверждение мутирующих операций
(`confirm_digest`/`confirm_target`); файловые инструменты (`import_image`/
`export_image`) доступны только внутри `mcp.filesDir`; секреты реестров и токены
агентам не возвращаются; данные реестра помечаются как недоверенный контент
(защита от prompt injection).

```bash
regpanel -c /etc/regpanel.yaml mcp          # stdio-сервер для агента
curl -fsS -H 'Authorization: Bearer $MCP_TOKEN' -H 'Content-Type: application/json' \
     -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' http://127.0.0.1:8080/mcp
```

## HTTP API

Все ответы — JSON (`{"error": "..."}` при ошибке), кроме выгрузок. При включённой
аутентификации — HTTP Basic. Изменяющие запросы требуют заголовок
`X-Regpanel-Request: 1` (защита от CSRF).

| Метод и путь | Параметры | Ответ |
|---|---|---|
| `GET /healthz`, `GET /readyz` | — | `ok` / `ready` (без аутентификации) |
| `GET /api/info` | — | заголовок, тема, язык по умолчанию, версия, список реестров, лимит загрузки |
| `GET /api/registries/{reg}/ping` | — | `{"ok": true}` или `{"ok": false, "error"}` |
| `GET /api/registries/{reg}/repositories` | — | `{"repositories": [...]}` |
| `GET /api/registries/{reg}/tags` | `repo` | `{"repository", "tags": [...]}` |
| `GET /api/registries/{reg}/manifest` | `repo`, `ref` (тег или digest) | сводка: `kind` (`image`/`index`/`schema1`/`unknown`), `digest`, `mediaType`, `manifest`, `platforms`, `layers`, `config`, `pullRef` |
| `GET /api/registries/{reg}/download/manifest` | `repo`, `ref` | исходный манифест, заголовок `Docker-Content-Digest` |
| `GET /api/registries/{reg}/download/blob` | `repo`, `digest`, [`kind`=`layer`/`config`, `mediaType`] | содержимое блоба |
| `GET /api/registries/{reg}/download/image` | `repo`, `ref`, [`platform`=`os/arch[/variant]`] | `application/x-tar` |
| `POST /api/registries/{reg}/upload` | `repo`, `tag`, [`platform`, `source`]; тело — архив | `{"format","digest","mediaType","reference","blobsPushed","blobsSkipped","bytesPushed"}` |
| `POST /api/registries/{reg}/copy` | `repo`, `ref` (тег или digest), `target` (реестр-приёмник), [`dstRepo`, `dstTag`, `platform`]; `{reg}` — источник | `{"source","target","digest","mediaType","blobsPushed","blobsSkipped","bytesPushed"}` |
| `POST /api/registries/{reg}/pull` | JSON-тело: `source` (ссылка на образ), [`username`, `password`, `token`, `insecure`, `repo`, `tag`, `platform`]; `{reg}` — приёмник; креды передаются в теле и не сохраняются | `{"source","target","digest","mediaType","blobsPushed","blobsSkipped","bytesPushed"}` |

Для `copy` и `pull` клиент может запросить стриминг прогресса заголовком
`Accept: application/x-ndjson`: тогда вместо одного JSON-ответа сервер посылает
поток событий `{"stage":"manifest|blob|skip",...}` (по строке на событие),
завершая его `{"stage":"done","result":{…}}` или
`{"stage":"error","error":"…"}` (HTTP 200 — заголовки уже отправлены). Ошибки
валидации (400/403/404) по-прежнему возвращаются обычным JSON-ответом до начала
потока. Отмена запроса клиентом прерывает операцию на сервере.

| `DELETE /api/registries/{reg}/tag` | `repo`, `tag` | `{"repository","tag","digest"}` |
| `DELETE /api/registries/{reg}/manifest` | `repo`, `ref` (digest) | `{"repository","reference"}` |
| `POST /api/registries/{reg}/cleanup` | JSON-тело: `repo`, `references` (теги/digest, 1…1000) | `{"repository","deleted":[...],"failed":[{"reference","error"}]}`; только для реестров с `containerAPI` |
| `POST /api/registries/{reg}/gc` | JSON-тело: [`deleteUntagged`] (можно пустое тело) | `{"started":true,"deleteUntagged":bool}`; `409` — сборка уже выполняется; только для реестров с `containerAPI` |
| `POST /mcp` | JSON-RPC 2.0 (`initialize`, `tools/list`, `tools/call`, `ping`); `Authorization: Bearer` или Basic панели | JSON-RPC-ответ либо `202` на уведомление; CSRF-заголовок не нужен; вне `/api` |

Коды: `400` — неверные параметры/архив, `401` — нет доступа к панели, `403` — CSRF или
реестр `readOnly`, `404` — нет реестра/репозитория/тега, `405` — реестр не разрешает
удаление (подсказка в тексте ошибки), `409` — сборка мусора уже выполняется, `413` — превышен
`maxUploadSize`, `429` — блокировка после неудачных входов, `502` — ошибка реестра
(включая отказ реестра в доступе — намеренно не `401`, чтобы браузер не путал его с
паролем панели), `504` — таймаут реестра. `400` также возвращается для `cleanup`/`gc`
у реестра без настроенного `containerAPI`.

Примеры:

```bash
P=https://localhost:8443; A=(-u admin:pass --cacert ca.pem)
curl -fsS "${A[@]}" "$P/api/registries/main/tags?repo=team/api" | jq -r '.tags[]'
curl -fsS "${A[@]}" -OJ "$P/api/registries/main/download/image?repo=team/api&ref=1.4.2&platform=linux/arm64"
curl -fsS "${A[@]}" -H 'X-Regpanel-Request: 1' -H 'Content-Type: application/x-tar' \
     --data-binary @myapp.tar "$P/api/registries/main/upload?repo=team/myapp&tag=1.0"
curl -fsS "${A[@]}" -H 'X-Regpanel-Request: 1' -H 'Content-Type: application/json' \
     -d '{"source":"nginx:1.25","repo":"team/nginx","tag":"1.25"}' \
     "$P/api/registries/main/pull"
# сборка мусора в реестре с containerAPI (Selectel и т.п.):
curl -fsS "${A[@]}" -H 'X-Regpanel-Request: 1' -H 'Content-Type: application/json' \
     -d '{"deleteUntagged":true}' "$P/api/registries/sel/gc"
# то же с прогрессом (события NDJSON по мере копирования):
curl -NsS "${A[@]}" -H 'X-Regpanel-Request: 1' -H 'Content-Type: application/json' \
     -H 'Accept: application/x-ndjson' \
     -d '{"source":"nginx:1.25","repo":"team/nginx","tag":"1.25"}' \
     "$P/api/registries/main/pull"
```
