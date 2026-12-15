# Конфигурация

Все настройки — в YAML. Полный пример со значениями по умолчанию:
[`examples/regpanel.yaml`](../examples/regpanel.yaml).

## Где ищется конфигурация

1. Флаги `-c/--config` (можно несколько раз): файл или каталог.
2. Переменная `REGPANEL_CONFIG` — список путей через `:` (в Windows — `;`).
3. По умолчанию первый существующий из: `./regpanel.yaml`,
   `$XDG_CONFIG_HOME/regpanel/config.yaml` (или `~/.config/regpanel/config.yaml`),
   `/etc/regpanel/config.yaml`, `/etc/regpanel/conf.d/`.

`--url` добавляет разовый реестр (имя `cli` или из `-r`) — удобно в терминале без файла.
Учётные данные для него — `REGPANEL_USERNAME`, `REGPANEL_PASSWORD`.

## Несколько файлов

Каталог читается нерекурсивно: `*.yaml` и `*.yml` в лексикографическом порядке, скрытые
файлы (включая служебные `..data` Kubernetes) пропускаются. Файлы сливаются по порядку:

- отображения — рекурсивно, более поздний файл переопределяет скаляры;
- `registries` и `server.auth.basic.users` — **объединяются**;
- прочие списки — заменяются целиком.

Типичная раскладка:

```text
/etc/regpanel/
├── 00-server.yaml        # listen, tls, auth
├── 10-registries.yaml    # общие реестры
└── 20-team-x.yaml        # реестры команды (добавляются к списку)
```

## Подстановка переменных окружения

В любом скалярном значении: `${VAR}`, `${VAR:-значение по умолчанию}`, `$$` → `$`.
Неопределённая переменная без значения по умолчанию — **ошибка конфигурации**
(защита от молча пустого пароля). Одиночный `$` без `{` остаётся как есть, поэтому
`robot$panel` и PBKDF2-хеши в YAML работают без экранирования.

## Параметры

### server

| Ключ | По умолчанию | Описание |
|---|---|---|
| `listen` | `127.0.0.1:8080` | адрес. В контейнере/сайдкаре — `0.0.0.0:<порт>` |
| `tls.enabled` | `false` | включить HTTPS |
| `tls.certFile`, `tls.keyFile` | — | PEM; оба или ни одного. Без них при `enabled: true` — самоподписанный сертификат |
| `tls.selfSigned.hosts` | `localhost, 127.0.0.1, ::1, hostname` | SAN самоподписанного сертификата |
| `tls.selfSigned.cacheDir` | — | сохранять сертификат (ключ `0600`) и переиспользовать, пока он действует > 24 ч и покрывает все hosts |
| `tls.selfSigned.validFor` | `8760h` | срок действия, ≥ 1h |
| `auth.basic.enabled` | `false` | HTTP Basic для панели и API (кроме `/healthz`, `/readyz`) |
| `auth.basic.realm` | `regpanel` | realm в `WWW-Authenticate` |
| `auth.basic.users[]` | — | `username` + ровно одно из `password`, `passwordFile`, `passwordHash` |
| `maxUploadSize` | `10GiB` | максимальный размер загружаемого архива (`B, KiB, MiB, GiB, TiB, KB, MB, GB, TB`) |
| `tempDir` | `$TMPDIR` | временные файлы загрузки (нужно место ≈ размеру архива, для `.tar.gz` — ещё на распаковку) |
| `readHeaderTimeout` | `10s` | защита от slowloris |
| `idleTimeout` | `120s` | keep-alive |
| `shutdownTimeout` | `15s` | graceful shutdown и смена листенера |
| `trustProxyHeaders` | `false` | IP клиента из `X-Forwarded-For` (для лимита попыток входа и логов) |
| `externalRegistries.enabled` | `true` | разрешить импорт образов из внешних реестров (Web/API `pull`, CLI `pull`) |
| `externalRegistries.allowPrivate` | `false` | разрешить источники на loopback, приватных (RFC1918/ULA) и link-local адресах |
| `externalRegistries.allowedHosts[]` | — | исключения SSRF-щита: хосты `host[:port]`, внутренние адреса им разрешены (порт в списке не учитывается) |

Пароль для `passwordHash`:

```bash
read -rs P && printf '%s' "$P" | regpanel hash-password   # pbkdf2-sha256$600000$...
```

### registries[]

| Ключ | По умолчанию | Описание |
|---|---|---|
| `name` | обязательно | `[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}`, уникально |
| `url` | обязательно | `http(s)://host[:port][/path]`, без учётных данных и query |
| `username` + `password` / `passwordFile` | — | Basic или получение Bearer-токена |
| `token` / `tokenFile` | — | статический Bearer-токен (несовместим с username) |
| `insecure` | `false` | не проверять TLS-сертификат реестра — только стенды |
| `caFile` | — | дополнительный CA (добавляется к системным) |
| `pullHost` | хост из `url` | для pull-команд в UI и `RepoTags` выгружаемых архивов |
| `timeout` | `60s` | таймаут API-запросов (загрузка/выгрузка блобов им не ограничена) |
| `pageSize` | `500` | размер страницы пагинации каталога и тегов |
| `readOnly` | `false` | запретить загрузку и удаление образов через панель/CLI |
| `containerAPI` | — | провайдерский API каталога/удаления вместо `/v2/_catalog` (см. ниже); без него — только Docker Registry API v2 |

#### registries[].containerAPI

У ряда провайдеров (напр. Selectel Container Registry) Docker Registry API v2 не отдаёт
каталог (`/v2/_catalog` — 404), но есть собственный Container API для просмотра и удаления.
Панель использует его для **просмотра (каталог, теги, проверка подключения), удаления
тегов/манифестов, пакетной очистки и сборки мусора**; сами образы (манифесты, блобы,
загрузка/выгрузка/копирование) по-прежнему идут через v2 по `url` реестра.

| Ключ | По умолчанию | Описание |
|---|---|---|
| `containerAPI.url` | обязательно | база API, напр. `https://cr.selcloud.ru/api` (путь `/api` включается в URL) |
| `containerAPI.registry` | обязательно | имя или id реестра у провайдера |
| `containerAPI.repoPrefix` | — | префикс имён репозиториев в пути Docker API (обычно имя реестра: образ `cr.selcloud.ru/<registry>/<image>`); пусто — имена как есть |
| `containerAPI.token` / `tokenFile` | — | готовый токен для заголовка `X-Auth-Token` (альтернатива `iam`; ровно один источник) |
| `containerAPI.iam` | — | динамическое получение токена через OpenStack Identity v3 (ровно один из `iam`/`token`/`tokenFile`) |
| `containerAPI.iam.authURL` | обязательно | адрес выпуска токенов, напр. `https://cloud.api.selcloud.ru/identity/v3/auth/tokens` |
| `containerAPI.iam.username` | обязательно | сервисный пользователь OpenStack |
| `containerAPI.iam.password` / `passwordFile` | обязательно | ровно одно |
| `containerAPI.iam.domain` | обязательно | имя домена — номер аккаунта; используется и для пользователя, и для проекта |
| `containerAPI.iam.project` | обязательно | имя или id проекта в аккаунте, в scope которого выпускается токен |

IAM-токен кешируется и обновляется автоматически за 5 минут до истечения (TTL из ответа
Identity v3, иначе 24 ч); при `401` от Container API токен сбрасывается и запрос повторяется
один раз. Учётные данные IAM — такие же секреты: читаются из файлов и попадают в отслеживание
изменений.

Пример (Selectel):

```yaml
registries:
- name: container_api
  url: https://cr.selcloud.ru         # энтрипоинт Docker API (манифесты, блобы)
  username: ${SEL_REGISTRY_USER}      # учётки Docker API — для манифестов/блобов
  passwordFile: /run/secrets/registry_password
  containerAPI:
    url: https://cr.selcloud.ru/api
    registry: my-registry             # имя или id реестра
    repoPrefix: my-registry           # репозитории Docker API: my-registry/<image>
    iam:
      authURL: https://cloud.api.selcloud.ru/identity/v3/auth/tokens
      username: ${SEL_API_USER}       # сервисный пользователь
      passwordFile: /run/secrets/iam_password
      domain: my-domain               # имя аккаунта
      project: my-project             # имя проекта в аккаунте
```

`ping` (`regpanel registries --ping`, `/api/registries/{reg}/ping`) для таких реестров
проверяет доступность провайдера (Container API), а не Docker-учёток: манифесты требуют
отдельного токена реестра (`username`/`password`/`token` в блоке реестра).

### mcp

Встроенный MCP-сервер (Model Context Protocol) для AI-агентов. Одна реализация
(JSON-RPC 2.0 на стандартной библиотеке) и два транспорта: `regpanel mcp` (stdio,
агент запускает процесс сам) и HTTP `POST /mcp` у работающей панели. Инструменты
работают напрямую с `registry.Client`, с учётом `readOnly` реестра. Подробности,
подключение агентов и таблица инструментов — `docs/mcp.md`.

| Ключ | По умолчанию | Описание |
|---|---|---|
| `mcp.enabled` | `false` | включить HTTP-эндпоинт `/mcp` у панели (на команду `regpanel mcp` не влияет) |
| `mcp.readOnly` | `true` | оставить только инструменты чтения (мутирующие скрыты и отклоняются) |
| `mcp.tools` | все доступные | белый список инструментов (см. таблицу в `docs/mcp.md`); пусто — все |
| `mcp.registries` | все | белый список реестров, доступных агенту; пусто — все |
| `mcp.filesDir` | — | абсолютный путь к каталогу-песочнице для `import_image`/`export_image`; пусто — файловые инструменты недоступны |
| `mcp.auth.tokens[]` | — | Bearer-токены агентов для HTTP |
| `mcp.auth.tokens[].name` | обязательно | имя токена (для журнала и отзыва) |
| `mcp.auth.tokens[].tokenHash` | обязательно | PBKDF2-хеш токена (`regpanel hash-password`) |

Валидация отклоняет неизвестные и дублирующиеся инструменты/реестры, пустые или
повторяющиеся имена токенов и неразбираемый хеш. Секреты в конфиг не попадают: для
HTTP хранится только хеш. Если ни `mcp.auth.tokens`, ни Basic панели не заданы,
эндпоинт принимает запросы только на loopback-адресе; на внешнем адресе без
аутентификации он вернёт `403` (в журнал пишется предупреждение).

```yaml
mcp:
  enabled: true          # POST /mcp на работающей панели
  readOnly: false        # разрешить мутирующие инструменты
  tools: [list_tags, inspect_image, get_manifest, copy_image, delete_tag]
  registries: [container_api]   # ограничить агента одним реестром
  filesDir: /var/lib/regpanel/files   # песочница import_image/export_image
  auth:
    tokens:
    - name: claude-code
      tokenHash: pbkdf2-sha256$600000$...$...   # regpanel hash-password
```

Аутентификация HTTP-эндпоинта (по приоритету): `mcp.auth.tokens` (обязательный
`Authorization: Bearer <токен>`); иначе Basic панели, если он включён; иначе
анонимный доступ только на loopback. `/mcp` намеренно вынесен из CSRF-проверки
панели — агент не присылает `X-Regpanel-Request`, — но отдаёт запросы только по
`POST` и проверяет `Origin` против `Host` (защита от DNS rebinding).

### log, ui, watch

| Ключ | По умолчанию | Описание |
|---|---|---|
| `log.level` | `info` | `debug` (включая журнал HTTP-запросов), `info`, `warn`, `error` |
| `log.format` | `text` | `text` или `json` |
| `ui.title` | `regpanel` | заголовок |
| `ui.theme` | `auto` | тема по умолчанию; выбор пользователя хранится в браузере |
| `ui.language` | `en` | язык интерфейса панели по умолчанию: `en`, `ru` или `zh`; выбор пользователя в переключателе шапки хранится в браузере и имеет приоритет |
| `watch.enabled` | `true` | отслеживать изменения |
| `watch.interval` | `2s` | период опроса, ≥ 200ms |

## Что применяется на лету

| Изменение | Поведение |
|---|---|
| реестры, учётные данные, `readOnly` | атомарная замена; текущие запросы доигрываются со старыми клиентами |
| пользователи, `auth.basic.enabled` | сразу |
| сертификат/ключ (содержимое файлов) | сразу, через `GetCertificate`, без разрыва соединений |
| `log.level` | сразу |
| `server.externalRegistries` | сразу — эндпоинт `pull` проверяет щит при каждом запросе; креды источника в конфиг не записываются |
| `containerAPI` (включая `iam.*`, `tokenFile`, `passwordFile`) | сразу — секретные файлы в том же отслеживании (sha256 содержимого), что и остальные |
| `mcp.*` (HTTP-эндпоинт, токены, `readOnly`, `tools`, `registries`, `filesDir`) | сразу — эндпоинт пересобирается со снимком конфигурации; `regpanel mcp` получает `notifications/tools/list_changed`; песочница `filesDir` открывается на каждый вызов |
| `ui.title`, `ui.language` | сразу — отдаются через `/api/info`; открытая вкладка подхватит значение при следующей перезагрузке, если в браузере нет собственного выбора |
| `listen`, `tls.enabled` | graceful перезапуск листенера; если новый адрес занят — откат на прежний |
| `log.format`, `watch.enabled` | требуют перезапуска процесса |
| невалидный YAML / ошибка валидации / нет файла секрета | изменение **не применяется**, в журнале `config reload failed`, работает прежняя конфигурация |

Запуск с `--url` или `serve --listen` отключает отслеживание файлов — иначе перечитывание
потеряло бы параметры командной строки.

Проверка перед выкладкой: `regpanel -c /etc/regpanel check-config`.

## Ограничения YAML-парсера

Поддерживается всё, что встречается в конфигурациях: блочные отображения и списки,
кавычки, `|`/`>` (с `-`/`+`), однострочные `[...]`/`{...}`, комментарии, `---`.
Явно отвергаются (с номером строки): якоря и алиасы (`&`, `*`, `<<`), теги (`!`),
многодокументные файлы, многострочные plain-скаляры, табуляция в отступах.
Скаляры типизируются по полю назначения: `yes`/`on` не превращаются в `true`, а
`password: 0123` остаётся строкой `0123`. Неизвестные ключи — ошибка (опечатки не
проходят молча).
