# Развёртывание

Варианты:

1. [Терминальное приложение](#1-терминальное-приложение) — локально, без установки.
2. [Сервис systemd](#2-сервис-systemd) — на хосте с реестром или отдельно.
3. [Контейнер](#3-контейнер-docker).
4. [Сайдкар в Docker Compose](#4-сайдкар-в-docker-compose).
5. [Сайдкар в Kubernetes](#5-сайдкар-в-kubernetes).

Общие правила:

- По умолчанию панель слушает `127.0.0.1:8080` без аутентификации — это безопасно только
  на рабочей станции. Как только `listen` не loopback — включайте `server.auth.basic`, а
  при доступе по сети — и TLS (иначе пароль идёт открытым текстом; сервис предупредит
  в журнале).
- Учётные данные реестров храните в файлах (`passwordFile`, `tokenFile`) или переменных
  окружения (`${VAR}`), а не в YAML под системой контроля версий.
- Для загрузки образов нужно свободное место в `tempDir` ≈ размеру архива
  (для `.tar.gz` — ×2 на время распаковки).

## Артефакты

- Бинарии `linux|darwin|windows` × `amd64|arm64`: GitHub Releases
  (`regpanel_<версия>_<os>_<arch>.tar.gz`, `checksums.txt`).
- Образ: `ghcr.io/alekseybb197/regpanel:<версия>` (`linux/amd64`, `linux/arm64`),
  distroless, пользователь `65532`, SBOM и provenance-аттестация.

Проверка загруженного бинаря:

```bash
sha256sum -c --ignore-missing checksums.txt
gh attestation verify oci://ghcr.io/alekseybb197/regpanel:1.0.0 --owner alekseybb197
```

## Версионирование

Источник версии — **аннотированный semver-тег `vX.Y.Z`** в `main`. Все три канала
сборки берут её оттуда и согласованы:

| Канал | Источник | Пример вывода `regpanel version` |
|---|---|---|
| `make build` / `make docker` | `git describe --tags --dirty --match 'v*.*.*'` | `v0.0.2` точно на теге; `v0.0.2-3-g1e44f98` после тега; суффикс `-dirty` при незакоммиченных правках |
| Бинарии GitHub Release (GoReleaser) | тег (`v{{ .Version }}` в ldflags) | `v0.0.2` |
| Контейнер | тег (`github.ref_name` в build-arg) | `v0.0.2` (сам docker-тег — `0.0.2`, без `v`) |

- Официальный артефакт всегда `vX.Y.Z` ровно: GoReleaser в релиз-режиме отказывается
  собирать из грязного дерева, а тег ставится на зелёный `main`.
- Dev-сборки после тега помечаются semver pre-release (`v0.0.2-3-g1e44f98`), dirty —
  суффиксом `-dirty`: такие сборки нельзя выдать за релиз.
- Пока тегов нет (либо команда git недоступна), версия — нулевая: `v0.0.0`.

### Выпуск релиза

```bash
# 1. Зафиксировать версию в CHANGELOG.md: [Unreleased] -> [X.Y.Z] - <дата>,
#    затем добавить новый пустый раздел [Unreleased].
# 2. На зелёном main:
git tag -a v0.0.2 -m "v0.0.2"
git push origin v0.0.2          # запускает .github/workflows/release.yml
# 3. Проверить: бинарии и checksums в GitHub Releases, ghcr.io/alekseybb197/regpanel:0.0.2
git tag -l --sort=-v:refname | head -3
```

Правило semver: breaking-изменения CLI, HTTP API или формата конфигурации —
`major`/`minor` по состоянию зрелости (до 1.0 — `minor`), совместимые возможности —
`minor`, исправления — `patch`. Тег ставит maintainer.

## 1. Терминальное приложение

```bash
tar xzf regpanel_1.0.0_linux_amd64.tar.gz && sudo install regpanel /usr/local/bin/

# разово, без файла конфигурации
REGPANEL_USERNAME=me REGPANEL_PASSWORD=... regpanel --url https://registry.example.com repos
regpanel --url https://registry.example.com serve        # панель на http://127.0.0.1:8080

# постоянная конфигурация пользователя
mkdir -p ~/.config/regpanel && cp examples/regpanel.yaml ~/.config/regpanel/config.yaml
regpanel serve
```

## 2. Сервис systemd

```bash
sudo useradd --system --no-create-home --shell /usr/sbin/nologin regpanel
sudo install -m 0755 regpanel /usr/local/bin/regpanel
sudo install -d -m 0750 -o root -g regpanel /etc/regpanel
sudo install -m 0640 -o root -g regpanel examples/regpanel.yaml /etc/regpanel/config.yaml
sudo install -m 0644 deploy/systemd/regpanel.service /etc/systemd/system/
sudo -u regpanel regpanel -c /etc/regpanel check-config
sudo systemctl daemon-reload && sudo systemctl enable --now regpanel
journalctl -u regpanel -f
```

Юнит запускает сервис в песочнице (`ProtectSystem=strict`, без capabilities), даёт
`/var/lib/regpanel` под кеш сертификата и временные файлы. Изменения в `/etc/regpanel`
подхватываются автоматически; `systemctl reload regpanel` (SIGHUP) — немедленно.

Пароли — отдельными файлами с правами `0640 root:regpanel`:

```yaml
server:
  auth:
    basic:
      enabled: true
      users:
        - username: admin
          passwordFile: /etc/regpanel/secrets/admin
```

## 3. Контейнер (Docker)

```bash
mkdir -p regpanel && cat > regpanel/config.yaml <<'EOF'
server:
  listen: 0.0.0.0:8080
registries:
  - name: main
    url: https://registry.example.com
    username: reader
    password: ${REGISTRY_PASSWORD}
EOF

docker run -d --name regpanel --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  -e REGISTRY_PASSWORD \
  -v "$PWD/regpanel:/etc/regpanel:ro" \
  --read-only --tmpfs /tmp:size=4g --cap-drop ALL --security-opt no-new-privileges \
  ghcr.io/alekseybb197/regpanel:1.0.0
```

Монтируйте **каталог**, а не одиночный файл: при bind mount файла редакторы и
`sed -i` создают новый inode, и контейнер продолжит видеть старое содержимое.
Встроенный `HEALTHCHECK` вызывает `regpanel healthcheck` (адрес и схема берутся из
конфигурации).

## 4. Сайдкар в Docker Compose

Панель разделяет сетевой namespace реестра (`network_mode: service:registry`) и
обращается к нему как к `http://localhost:5000` — реестр можно вообще не публиковать
наружу, если push/pull идёт через другой фронт. Готовый пример:
[`deploy/compose`](../deploy/compose).

```bash
cd deploy/compose
mkdir -p secrets && openssl rand -base64 18 > secrets/admin && chmod 0644 secrets/admin
docker compose up -d
docker compose logs regpanel | grep sha256=   # отпечаток самоподписанного сертификата
```

Порт панели публикуется в сервисе `registry` (общий namespace). Контейнер панели —
read-only, без capabilities; состояние (кеш сертификата) и временные файлы — в томах.

## 5. Сайдкар в Kubernetes

Манифест: [`deploy/kubernetes/registry-with-regpanel.yaml`](../deploy/kubernetes/registry-with-regpanel.yaml).

```bash
kubectl create namespace registry
kubectl -n registry create secret generic regpanel-auth \
  --from-literal=admin-password-hash="$(read -rs P && printf '%s' "$P" | regpanel hash-password)"
kubectl -n registry apply -f deploy/kubernetes/registry-with-regpanel.yaml
kubectl -n registry port-forward svc/regpanel 8443:443   # https://localhost:8443
```

Ключевые моменты:

- ConfigMap монтируется **каталогом без `subPath`** — kubelet атомарно меняет симлинк
  `..data`, regpanel видит изменение за `watch.interval` (+ задержка синхронизации
  kubelet, обычно до минуты). С `subPath` обновления не доходят до пода.
- Хеш пароля приходит из Secret через переменную окружения и подставляется в YAML
  (`passwordHash: ${REGPANEL_ADMIN_HASH}`). Альтернатива — смонтировать Secret
  каталогом и использовать `passwordFile`.
- `readOnlyRootFilesystem: true`; временные файлы загрузки — `emptyDir` с `sizeLimit`.
- Пробы: `/readyz` и `/healthz` доступны без аутентификации.
- Для публичного доступа поставьте Ingress с сертификатом (cert-manager), а панель
  оставьте на самоподписанном TLS внутри кластера или `tls.enabled: false` за
  Ingress-ом с TLS-терминацией. При TLS-терминации на Ingress включите
  `trustProxyHeaders: true`, чтобы лимит неудачных входов работал по реальному IP.
  Увеличьте `proxy-body-size` / таймауты Ingress под размер образов.

## TLS

| Режим | Конфигурация | Замечания |
|---|---|---|
| HTTP | `tls.enabled: false` | по умолчанию; только localhost или за TLS-прокси |
| Самоподписанный | `tls.enabled: true` | ECDSA P-256, SAN из `selfSigned.hosts`; отпечаток SHA-256 пишется в журнал при старте — сверяйте его при первом входе. С `cacheDir` сертификат переживает перезапуск, иначе браузер будет предупреждать после каждого старта |
| Свой сертификат | `tls.enabled: true` + `certFile` + `keyFile` | PEM, цепочка в `certFile`. Ротация (cert-manager, certbot) — просто перезаписать файлы: сертификат перечитывается без перезапуска. Истёкший сертификат не применяется |

Минимальная версия протокола — TLS 1.2, HTTP/2 включён.

## Обновление

Бинарь: заменить файл и `systemctl restart regpanel`. Контейнер: сменить тег образа.
Состояния, требующего миграции, нет; конфигурация обратно совместима в пределах major-версии.
