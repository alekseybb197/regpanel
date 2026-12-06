#!/usr/bin/env bash
# Стендовые тесты regpanel против настоящего Docker Registry.
#
#   test/stand/run.sh              поднять стенд, прогнать тесты, удалить стенд
#   KEEP=1 test/stand/run.sh       оставить стенд работать (панель: https://localhost:8080)
#   SKIP_DOCKER_LOAD=1 ...         пропустить проверку совместимости с docker load/push
#
# Требования: docker с compose v2, go ≥ 1.24, openssl, curl.
set -euo pipefail

cd "$(dirname "$0")"
STAND_DIR=$(pwd)
ROOT=$(cd ../.. && pwd)
COMPOSE=(docker compose -p regpanel-stand -f "$STAND_DIR/docker-compose.yml")
WORK="$STAND_DIR/.secrets/work"

log() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }

cleanup() {
  local rc=$?
  if [[ $rc -ne 0 ]]; then
    log "Логи стенда (ошибка, код $rc)"
    "${COMPOSE[@]}" logs --no-color --tail=200 || true
  fi
  rm -f "$STAND_DIR"/conf.d/99-*.yaml
  if [[ "${KEEP:-0}" != "1" ]]; then
    "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
    rm -rf "$STAND_DIR/.secrets"
  else
    log "Стенд оставлен: https://localhost:8080 (stand / $(cat "$STAND_DIR/.secrets/panel-password"))"
  fi
  exit $rc
}
trap cleanup EXIT

wait_url() { # url [curl-args...]
  local url=$1; shift
  for _ in $(seq 1 60); do
    if curl -fsk -o /dev/null "$@" "$url"; then return 0; fi
    sleep 1
  done
  echo "timeout waiting for $url" >&2
  return 1
}

log "Секреты стенда"
mkdir -p "$STAND_DIR/.secrets" "$WORK"
PANEL_PASS=$(openssl rand -hex 12)
REG_PASS=$(openssl rand -hex 12)
printf '%s' "$PANEL_PASS" >"$STAND_DIR/.secrets/panel-password"
printf '%s' "$REG_PASS" >"$STAND_DIR/.secrets/registry-password"
docker run --rm --entrypoint htpasswd httpd:2.4-alpine -Bbn stand "$REG_PASS" >"$STAND_DIR/.secrets/htpasswd"
# контейнер regpanel работает от uid 65532 — секреты стенда должны быть читаемы
chmod 0755 "$STAND_DIR/.secrets" "$WORK"
chmod 0644 "$STAND_DIR"/.secrets/panel-password "$STAND_DIR"/.secrets/registry-password "$STAND_DIR"/.secrets/htpasswd

log "Сборка и запуск стенда"
"${COMPOSE[@]}" up -d --build
wait_url http://localhost:5000/v2/
wait_url http://localhost:5001/v2/ -u "stand:$REG_PASS"
wait_url https://localhost:8080/healthz

log "Healthcheck внутри контейнера"
"${COMPOSE[@]}" exec -T regpanel /usr/local/bin/regpanel healthcheck

log "E2E-тесты (Go)"
export E2E_REGISTRY_URL=http://localhost:5000
export E2E_AUTH_REGISTRY_URL=http://localhost:5001
export E2E_AUTH_USER=stand
export E2E_AUTH_PASSWORD=$REG_PASS
export E2E_PANEL_URL=https://localhost:8080
export E2E_PANEL_USER=stand
export E2E_PANEL_PASSWORD=$PANEL_PASS
export E2E_PANEL_REGISTRY=local
export E2E_PANEL_CONF_DIR=$STAND_DIR/conf.d
(cd "$ROOT" && go test -tags e2e -count=1 -v ./test/e2e/)

log "Проверка второго реестра через панель"
curl -fsSk -u "stand:$PANEL_PASS" https://localhost:8080/api/registries/secured/ping | grep -q '"ok":true'

if [[ "${SKIP_DOCKER_LOAD:-0}" != "1" ]]; then
  IMG=localhost:5000/stand/busybox
  log "Совместимость с Docker: push → выгрузка через панель → docker load → run"
  docker pull -q busybox:1.36
  docker tag busybox:1.36 "$IMG:1.36"
  docker push -q "$IMG:1.36"
  docker image rm "$IMG:1.36" >/dev/null
  curl -fsSk -u "stand:$PANEL_PASS" -o "$WORK/busybox.tar" \
    "https://localhost:8080/api/registries/local/download/image?repo=stand/busybox&ref=1.36"
  docker load -i "$WORK/busybox.tar" | tee "$WORK/load.log"
  grep -q "$IMG:1.36" "$WORK/load.log"
  docker run --rm "$IMG:1.36" echo regpanel-load-ok | grep -q regpanel-load-ok

  log "Обратная загрузка архива CLI-командой в другой реестр и docker pull"
  chmod 0644 "$WORK/busybox.tar"
  docker run --rm --network host -v "$WORK:/work:ro" \
    -e REGPANEL_USERNAME=stand -e REGPANEL_PASSWORD="$REG_PASS" \
    regpanel:stand --url http://localhost:5001 import /work/busybox.tar stand/busybox:reimported
  echo "$REG_PASS" | docker login -u stand --password-stdin localhost:5001 >/dev/null
  docker pull -q localhost:5001/stand/busybox:reimported
  docker run --rm localhost:5001/stand/busybox:reimported echo regpanel-import-ok | grep -q regpanel-import-ok
  docker logout localhost:5001 >/dev/null
  docker image rm -f "$IMG:1.36" localhost:5001/stand/busybox:reimported >/dev/null || true
fi

log "Стендовые тесты пройдены"
