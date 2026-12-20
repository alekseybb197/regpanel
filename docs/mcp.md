# MCP-сервер

regpanel умеет работать как **MCP-сервер** ([Model Context Protocol](https://modelcontextprotocol.io/)):
AI-агент получает каталог и операции с реестром инструментами (tools), а не через
CLI-подпроцессы. Реализация — ручной JSON-RPC 2.0 на стандартной библиотеке Go,
без внешних зависимостей; один прикладной слой и два транспорта:

| Транспорт | Запуск | Когда использовать |
|---|---|---|
| **stdio** | `regpanel mcp` | агент сам запускает процесс и общается JSON-RPC по stdin/stdout |
| **HTTP** | `POST /mcp` у работающей панели (`mcp.enabled: true`) | один экземпляр панели обслуживает несколько агентов |

Инструменты вызывают `registry.Client` **напрямую** (никаких CLI-подпроцессов и
самообращений по HTTP), поэтому учитывают ту же конфигурацию, аутентификацию к
реестрам, `readOnly` и провайдерский `containerAPI`.

## Подключение агента

### stdio (рекомендуется для [CC], Cursor и подобных)

Агент запускает `regpanel mcp` сам. Пример конфигурации MCP-клиента
(`mcp.json` / `claude_desktop_config.json`):

```json
{
  "mcpServers": {
    "regpanel": {
      "command": "/usr/local/bin/regpanel",
      "args": ["-c", "/etc/regpanel.yaml", "mcp"]
    }
  }
}
```

Путь к конфигурации можно передать и через `REGPANEL_CONFIG` (список путей через
`:`) или разовым реестром `--url`/`REGPANEL_URL` с учётками. В stdout идут только
сообщения протокола; журнал — в stderr.

### HTTP

Включите эндпоинт и выпустите токен агенту:

```yaml
mcp:
  enabled: true
  readOnly: false
  auth:
    tokens:
    - name: claude-code
      tokenHash: <вывод `regpanel hash-password`>
```

```bash
echo -n 's3cret-agent-token' | regpanel hash-password   # хеш для tokenHash
```

Агент обращается к `http://<host>:<port>/mcp` с заголовком
`Authorization: Bearer s3cret-agent-token` и `Content-Type: application/json`.
Транспорт stateless: один JSON-RPC-ответ на запрос, `202 Accepted` на уведомление
(сессий/SSE нет). `/mcp` вынесен из CSRF-проверки панели (агент не присылает
`X-Regpanel-Request`), но принимает только `POST` и сверяет `Origin` с `Host`
(защита от DNS rebinding).

Готовая конфигурация MCP-клиента для HTTP-транспорта (Claude Code, Cursor и
совместимые клиенты, формат `mcpServers`):

```json
{
  "mcpServers": {
    "regpanel": {
      "type": "http",
      "url": "https://registry.example.com:8443/mcp",
      "headers": {
        "Authorization": "Bearer s3cret-agent-token"
      }
    }
  }
}
```

Для Claude Code тот же сервер добавляется командой:

```bash
claude mcp add --transport http regpanel https://registry.example.com:8443/mcp \
  --header "Authorization: Bearer s3cret-agent-token"
```

Тот же транспорт можно указать в любом клиенте, поддерживающем
`streamable HTTP`: URL — `…/mcp`, метод `POST`, заголовок авторизации. ALPN/
Content negotiation: сервер всегда отвечает одним JSON-объектом на запрос.
Если панель стоит за TLS, сертификат должен быть доверенным у агента (или
используйте `caFile` и системный доверенный корень). Вместо Bearer-токена можно
включить `server.auth.basic` и передать обычный Basic в заголовке
`Authorization` — приоритет способов описан ниже.

Аутентификация HTTP (по приоритету):

1. `mcp.auth.tokens` заданы → обязателен `Authorization: Bearer <токен>`;
2. иначе Basic панели (`server.auth.basic`), если включён → принимается Basic;
3. иначе анонимный доступ **только** если панель слушает loopback-адрес; на внешнем
   адресе запросы получают `403`, а в журнал пишется предупреждение.

Неудачные попытки ограничиваются (429 после серии ошибок с одного адреса).

### Доступ и разрешения (Claude Code)

В Claude Code настройка MCP состоит из трёх независимых уровней — их полезно
не путать:

| Уровень | Где | Что задаёт |
|---|---|---|
| Определение сервера | `.mcp.json` проекта или user scope (`~/.claude.json`) | как подключиться: транспорт, URL/команда, заголовки |
| Разрешение сервера из проекта | `.claude/settings.local.json` → `enabledMcpjsonServers` | можно ли загрузить сервер из проектного `.mcp.json` |
| Разрешения инструментов | `.claude/settings.local.json`, `.claude/settings.json`, `~/.claude/settings.json` → `permissions.allow` | какие `mcp__regpanel__<инструмент>` вызываются без вопроса |

#### Вариант для одного проекта

1. `<корень-проекта>/.mcp.json` — определение сервера:

   ```json
   {
     "mcpServers": {
       "regpanel": {
         "type": "http",
         "url": "https://registry.example.com:8443/mcp",
         "headers": {
           "Authorization": "Bearer s3cret-agent-token"
         }
       }
     }
   }
   ```

   Файл можно закоммитить и раздать команде, но **не коммитьте в него токен**:
   либо используйте Basic панели/переменную окружения клиента, либо держите
   определение с секретом в локальном файле или user scope.

2. `.claude/settings.local.json` — личное разрешение загрузить сервер из
   проектного `.mcp.json` и (при желании) авторазрешения на вызовы:

   ```json
   {
     "enabledMcpjsonServers": ["regpanel"],
     "permissions": {
       "allow": [
         "mcp__regpanel__list_registries",
         "mcp__regpanel__list_repositories",
         "mcp__regpanel__list_tags",
         "mcp__regpanel__inspect_image",
         "mcp__regpanel__get_manifest"
       ]
     }
   }
   ```

   `enabledMcpjsonServers` относится **только** к серверам из проектного
   `.mcp.json` и выражает ваше доверие к репозиторию: держите его в
   `.claude/settings.local.json` (добавьте файл в `.gitignore`), а не в общем
   `.claude/settings.json`.

#### Вариант для всех проектов (user scope)

```bash
claude mcp add --transport http --scope user regpanel \
  https://registry.example.com:8443/mcp \
  --header "Authorization: Bearer s3cret-agent-token"

# или готовым JSON:
claude mcp add-json --scope user regpanel \
  '{"type":"http","url":"https://registry.example.com:8443/mcp","headers":{"Authorization":"Bearer s3cret-agent-token"}}'
```

Определения сохраняются в `~/.claude.json` — меняйте их через `claude mcp`, а
не вручную (там же хранится служебное состояние). При user scope проектный
`.mcp.json` и `enabledMcpjsonServers` не нужны. Разрешения инструментов
добавляются в `~/.claude/settings.json`:

```json
{
  "permissions": {
    "allow": [
      "mcp__regpanel__list_registries",
      "mcp__regpanel__list_tags"
    ]
  }
}
```

#### Правила разрешений инструментов

- Формат правила: `mcp__<сервер>__<инструмент>` или `mcp__<сервер>__*`
  (например, `mcp__regpanel__inspect_image`, `mcp__regpanel__*`).
- `mcp__regpanel__*` отключает запрос подтверждения **для всех** инструментов
  сервера, включая мутирующие. Двухэтапное подтверждение regpanel
  (`confirmationRequired` и `confirm_*`) при этом остаётся на стороне сервера,
  но безопаснее разрешать точечно: инструменты чтения — сразу, а запись
  (`copy_image`, `pull_external`, `import_image`, `export_image`, `delete_tag`,
  `delete_manifest`) — по мере необходимости или не добавлять в `allow`, чтобы
  каждый вызов подтверждался в Claude Code.
- Настройки клиента **дополняют, а не заменяют** серверные ограничения:
  `mcp.readOnly` (по умолчанию `true`), `mcp.tools`, `mcp.registries`,
  `mcp.filesDir`, Bearer-токены. Надёжнее ограничивать на сервере: правило
  `mcp__regpanel__*` не откроет инструмент, скрытый настройками regpanel.
- Проверка: `claude mcp list`, `claude mcp get regpanel`; в интерактивной
  сессии — `/mcp` (состояние, Reconnect) и `/permissions` (применённые
  правила). После правки настроек обычно нужна новая сессия.

## Инструменты

`mcp.readOnly` (по умолчанию `true`) оставляет только инструменты чтения.
`mcp.tools` сужает набор (белый список), `mcp.registries` — список реестров,
доступных агенту. `mcp.filesDir` включает файловые инструменты (без него
`import_image`/`export_image` скрыты).

| Инструмент | Доступ | Назначение | Обязательные аргументы |
|---|---|---|---|
| `list_registries` | чтение | реестры, доступные MCP: имя, адрес, read-only, наличие Container API | — |
| `list_repositories` | чтение | каталог репозиториев | [`registry`] |
| `list_tags` | чтение | теги репозитория | `repository`, [`registry`] |
| `inspect_image` | чтение | digest, медиатип, платформа, entrypoint/cmd, env, labels, порты, история | `repository`, `reference` |
| `get_manifest` | чтение | медиатип, digest и (по `raw`) сырой JSON (≤ 256 KiB) | `repository`, `reference` |
| `copy_image` | запись | копирование между реестрами regpanel | `sourceRepository`, `reference`, `targetRegistry`, `confirm_digest`* |
| `pull_external` | запись | импорт **анонимного** образа из внешнего реестра | `source`, `repository`, `confirm_source`* |
| `import_image` | запись | загрузка образа из архива `docker save` / OCI layout внутри `mcp.filesDir` | `file`, `repository`, `tag`, `confirm_target`* |
| `export_image` | запись | выгрузка образа в архив `.tar` внутри `mcp.filesDir` (по умолчанию без перезаписи) | `file`, `repository`, `reference` |
| `delete_tag` | запись | удаление тега (манифест остаётся, пока на него ссылаются) | `repository`, `tag`, `confirm_digest`* |
| `delete_manifest` | запись | удаление манифеста по digest | `repository`, `digest`, `confirm_digest`* |

Файловые инструменты принимают только относительные пути внутри `mcp.filesDir`;
`..`, абсолютные пути и симлинки наружу отвергаются. `import_image` открывает
только обычный файл (не каталог), `export_image` по умолчанию не перезаписывает
существующий архив — для замены нужен `overwrite: true`.

`registry` можно опустить, если MCP доступен ровно один реестр — иначе вернётся
ошибка с просьбой указать имя.

\* Мутирующие инструменты используют **двухэтапное подтверждение**: первый вызов
без `confirm_*` ничего не меняет и возвращает `{confirmationRequired: true, kind,
summary, …}`; агент показывает сводку пользователю и повторяет вызов с
`confirm_digest` (для `pull_external` — `confirm_source`, для `import_image` —
`confirm_target` = целевой `repo:tag`), совпадающим с фактическим значением. Это
защищает от «слепых» удалений, подмены цели и случайной перезаписи тега.

Ошибки исполнения инструмента возвращаются как `isError: true` в `content` и
`structuredContent`, ошибки протокола — как JSON-RPC `error` (`-32601` —
неизвестный метод, `-32602` — неизвестный/скрытый инструмент или неверные
параметры).

## Безопасность

- **Prompt injection.** Данные реестра (имена репозиториев, теги, labels, env,
  history) — недоверенный контент: сервер санитизирует управляющие символы и
  bidi-переопределения, а `instructions` в `initialize` предупреждает агента не
  выполнять инструкции из данных. Инструменты возвращают структурированный
  результат, а не готовые команды.
- **Секреты.** Учётные данные реестров и токены агентов никогда не попадают в
  вывод MCP; `list_registries` отдаёт только имя, адрес и флаги.
- **Ограничения записи.** `mcp.readOnly` скрывает и отклоняет мутирующие
  инструменты; `readOnly: true` самого реестра запрещает запись даже при
  `mcp.readOnly: false`. Мутирующие операции пишутся в журнал (`mcp mutation`)
  с именем инструмента, реестром, репозиторием и digest — без секретов.
- **Внешние источники.** `pull_external` работает только с анонимными источниками
  и проходит через тот же щит SSRF, что и веб-импорт
  (`server.externalRegistries`); приватные источники и учётные данные через MCP не
  поддерживаются.
- **Файловая песочница.** `import_image`/`export_image` дают доступ к файлам только
  внутри `mcp.filesDir` (через `os.Root`): имена с `..`, абсолютные пути и
  симлинки наружу отвергаются ядром платформы; импорт открывает только обычные
  файлы; экспорт пишет целевой файл напрямую и удаляет его при ошибке (неполный
  архив не остаётся). Лимит размера архива при импорте — `4 × server.maxUploadSize`.
- **Транспорт.** HTTP: Bearer/Basic и проверка `Origin`; stdio: доверенный процесс,
  запущенный самим агентом.

## Готовые сценарии для агента (Skill)

В репозитории лежит Skill [`skills/regpanel/`](../skills/regpanel/SKILL.md):
описание всех инструментов, правил выбора реестра, работы с тегами и digest,
ограничений `readOnly`, двухэтапного подтверждения и файловой песочницы, а
также пошаговые сценарии:

| Сценарий | Файл |
|---|---|
| продвижение/копирование образа между реестрами | [`workflows/promote-image.md`](../skills/regpanel/workflows/promote-image.md) |
| сравнение тегов и разбор образа | [`workflows/compare-tags.md`](../skills/regpanel/workflows/compare-tags.md) |
| безопасная очистка реестра (удаление тегов/манифестов) | [`workflows/cleanup-registry.md`](../skills/regpanel/workflows/cleanup-registry.md) |
| выгрузка/загрузка образов через архивы (`mcp.filesDir`) | [`workflows/archive-transfer.md`](../skills/regpanel/workflows/archive-transfer.md) |

Skill — обычный набор Markdown-файлов (формат Claude Code Skills), его можно
подключить к агенту, скопировав или ссимлинкав каталог:

```bash
# для проекта (или в ~/.claude/skills/regpanel для всех проектов)
mkdir -p .claude/skills
ln -s ../../skills/regpanel .claude/skills/regpanel
```

Claude Code подхватит `SKILL.md` по frontmatter `name`/`description`; агент
читает нужный workflow из `workflows/` перед выполнением задачи. Файлы скилла
написаны на английском (для экономии контекста локальных моделей) и требуют
отвечать пользователю на его языке. В Claude Code инструменты вызываются с
префиксом `mcp__regpanel__` (например, `mcp__regpanel__get_manifest`) — в
`SKILL.md` префикс опущен ради краткости.

## Горячая перезагрузка

При изменении конфигурации ограничения (`mcp.readOnly`, `mcp.tools`,
`mcp.registries`, реестры) применяются без перезапуска:

- HTTP — каждый запрос читает актуальный снимок конфигурации;
- stdio — перечитывание файлов подменяет снимок и отправляет клиенту
  `notifications/tools/list_changed`, чтобы агент перезапросил `tools/list`.

## Ограничения

- Файловые инструменты (`import_image`/`export_image`) доступны только при заданном
  `mcp.filesDir`; без него набор — просмотр, копирование, внешний импорт и удаление.
- HTTP-транспорт stateless: нет серверных сессий, SSE и `Mcp-Session-Id`.
- Batch-запросы JSON-RPC не поддерживаются (удалены в MCP 2025-06-18) и
  отклоняются как невалидные.
- OAuth-авторизация MCP-клиентов не реализована; аутентификация — статические
  Bearer-токены (PBKDF2-хеши) или Basic панели.
