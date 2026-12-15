# regpanel

[English](README.md) · **Русский** · [中文](README.zh.md)

Веб-панель и CLI для Docker Registry (Distribution API v2 / OCI Distribution Spec).
Один статический бинарь без внешних зависимостей: работает и как терминальная
утилита, и как сервис — самостоятельно или сайдкаром рядом с реестром.

- **Просмотр**: каталог репозиториев, теги, манифесты (образы, multi-platform индексы,
  OCI-артефакты), конфигурация образа, слои, история сборки.
- **Выгрузка**: образ целиком (`.tar`, совместим с `docker load` и OCI Image Layout),
  манифест, отдельный слой или конфигурация. Для multi-arch — выбор платформы.
- **Загрузка**: архив `docker save` / OCI layout (`.tar` или `.tar.gz`) в указанный
  `repo:tag`, с дедупликацией уже имеющихся блобов.
- **Импорт из внешних реестров**: образ из реестра, не описанного в конфигурации
  (Docker Hub, ghcr.io, quay.io, приватные), с разовыми учётными данными, которые
  нигде не сохраняются; щит SSRF для адресов источника.
- **Удаление**: тег или манифест по digest (в веб-интерфейсе, CLI и HTTP API);
  подсказка при `405` от `registry:2` с выключенным `storage.delete.enabled`.
  Диск освобождает сборка мусора реестра:
  `docker exec registry registry garbage-collect /etc/docker/registry/config.yml`.
- **Копирование между реестрами**: серверное копирование образа из одного
  подключённого реестра в другой с сохранением digest; multi-arch индекс целиком
  или одна платформа.
- **Прогресс и отмена**: длительные копирование/импорт стримят NDJSON-события
  прогресса в веб-панель (живые счётчики, кнопка отмены).
- **Несколько реестров** в одной панели; Basic и Bearer (token) аутентификация к реестрам,
  режим только для чтения.
- **Настройки только в YAML** (один файл, несколько файлов или каталог `conf.d/`),
  изменения применяются на лету; невалидная конфигурация не ломает работающий сервис.
- **Доступ к панели**: localhost без аутентификации по умолчанию; HTTP Basic (открытый
  пароль, файл или PBKDF2-хеш); HTTP или HTTPS с собственным либо автоматически
  созданным самоподписанным сертификатом.
- **Интерфейс**: светлая/тёмная тема, переключатель английского/русского/китайского
  (язык по умолчанию задаётся `ui.language`, выбор запоминается в браузере),
  панель списка + панель сведений, операции по правой кнопке мыши, клавиатурная
  навигация.

![Панель](docs/img/ui-dark-ru.png)

## Быстрый старт

```bash
# реестр для экспериментов (distribution); REGISTRY_STORAGE_DELETE_ENABLED=true
# включает удаление тегов/манифестов через панель (без него реестр отвечает 405)
docker run -d -p 5001:5000 --name registry \
  -e REGISTRY_STORAGE_DELETE_ENABLED=true registry:2

# или лёгкий OCI-реестр zot (образ под arm64; для amd64 используйте zot-linux-amd64)
docker run -d --name my-zot -p 5002:5000 ghcr.io/project-zot/zot-linux-arm64:latest

# сборка (Go ≥ 1.24) — или скачайте бинарь со страницы Releases
make build                      # → bin/regpanel

# панель на http://127.0.0.1:8080 для одного реестра, без файла конфигурации
bin/regpanel --url http://localhost:5001 serve      # для distribution
bin/regpanel --url http://localhost:5002 serve      # для zot

# или с конфигурацией
bin/regpanel -c examples/regpanel.yaml serve
```

> **macOS:** бинарь из релизного архива помечается карантином Gatekeeper. Если macOS
> отказывается запускать его, снимите атрибут один раз:
> `xattr -d com.apple.quarantine <путь к regpanel>`.

Удаление тега/манифеста записи в реестре убирает сразу, но диск освобождает только
сборка мусора реестра. Для `registry:2` после удаления выполните:

```bash
docker exec registry registry garbage-collect /etc/docker/registry/config.yml
```

Контейнер:

```bash
docker run --rm -p 127.0.0.1:8080:8080 \
  -v "$PWD/examples/regpanel.yaml:/etc/regpanel/config.yaml:ro" \
  ghcr.io/alekseybb197/regpanel:latest
```

> В контейнере `server.listen` должен быть `0.0.0.0:8080`, иначе порт не будет доступен
> снаружи. Для доступа не с localhost включайте `server.auth.basic` (и TLS).

## CLI

Глобальные флаги (`-c`, `-r`, `--url`, `--json`, `--insecure`) принимаются как до,
так и после имени команды.

```text
regpanel [-c конфиг]... [-r реестр] [--url URL] <команда>

serve                         веб-панель
registries [--ping]           реестры из конфигурации
repos                         каталог
tags <repo>                   теги
manifest <ref> [--platform]   манифест (JSON)
config <ref> [--platform]     конфигурация образа (JSON)
export <ref> -o img.tar       выгрузить образ (docker load / OCI layout)
layer <repo@digest> -o file   выгрузить слой
import <img.tar> <repo:tag>   загрузить образ
pull <ссылка> <repo:tag> --to <реестр>  импорт из внешнего реестра
delete <repo:tag|repo@digest> удалить тег или манифест [-y]
copy <src-ref> <dst-repo:tag> --to <реестр>  копировать образ [--platform]
mcp                           MCP-сервер для AI-агентов (stdio, JSON-RPC)
cleanup <repo> <ref>... [-y]  пакетное удаление тегов/digest (Container API)
gc [--untagged] [-y]          запуск сборки мусора реестра (Container API)
check-config                  проверить конфигурацию
hash-password                 PBKDF2-хеш пароля для server.auth
healthcheck                   проверка живости сервиса (Docker HEALTHCHECK)
```

Примеры:

```bash
regpanel -r prod tags team/api
regpanel export team/api:1.4.2 --platform linux/arm64 -o api.tar && docker load -i api.tar
docker save myapp:dev | gzip > myapp.tar.gz && regpanel import myapp.tar.gz team/myapp:dev
regpanel pull nginx:1.25 team/nginx:1.25 --to prod
regpanel delete team/api:1.4.1           # удалить тег (спросит подтверждение)
regpanel delete team/api@sha256:… -y     # удалить манифест по digest без вопроса
regpanel -r staging copy team/api:1.4.2 team/api:1.4.2 --to prod   # перенести образ между реестрами
regpanel --json repos | jq -r '.repositories[]'
printf '%s' 'S3cret!' | regpanel hash-password
```

## Документация

| Документ | Содержание |
|---|---|
| [docs/architecture.md](docs/architecture.md) | устройство, диаграммы, потоки данных |
| [docs/configuration.md](docs/configuration.md) | все параметры YAML, слияние файлов, hot-reload |
| [docs/deployment.md](docs/deployment.md) | бинарь + systemd, Docker, сайдкар в Compose и Kubernetes, TLS, auth |
| [docs/usage.md](docs/usage.md) | интерфейс, горячие клавиши, HTTP API |
| [docs/mcp.md](docs/mcp.md) | MCP-сервер для AI-агентов: подключение, инструменты, безопасность, [skill](skills/regpanel/SKILL.md) |
| [docs/security.md](docs/security.md) | модель угроз и меры защиты |
| [docs/testing.md](docs/testing.md) | юнит-тесты, стенд, CI |

## Разработка

```bash
make test     # юнит-тесты с -race
make lint     # gofmt, go vet, staticcheck
make e2e      # стенд registry:2 + сайдкар в docker compose и стендовые тесты
make docker   # образ
```

Участие в разработке — процесс, ветки, стандарты кода и требования к PR:
[CONTRIBUTING.md](CONTRIBUTING.md). Шаблоны issues — в `.github/ISSUE_TEMPLATE/`.

Изменения фиксируются в [CHANGELOG.md](CHANGELOG.md).
