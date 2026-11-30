#!/bin/bash
#запуск Patroni в контейнере (без systemd).
#1. валидируем переменные, без которых узел бессмысленен
#2. рендерим patroni.yml.tmpl -> patroni.yml
#3. готовим PGDATA/каталоги логов (volume может быть пустым или принадлежать root)
#4. мягко ждём DCS (не фатально: Patroni умеет ретраить DCS)
#5. отдаём процесс Patroni под uid postgres - PostgreSQL не стартует от root
set -euo pipefail

: "${WALRUS_NODE_NAME:?WALRUS_NODE_NAME не задан}"
: "${WALRUS_SCOPE:?WALRUS_SCOPE не задан}"
: "${WALRUS_PG_CONNECT_ADDRESS:?WALRUS_PG_CONNECT_ADDRESS не задан}"
: "${WALRUS_REST_CONNECT_ADDRESS:?WALRUS_REST_CONNECT_ADDRESS не задан}"

CONF_DIR="${WALRUS_PATRONI_CONFIG_DIR:-/etc/patroni}"
CONF="${CONF_DIR}/patroni.yml"
TMPL="${CONF}.tmpl"
DATA_DIR="${WALRUS_PG_DATA_DIR:-/var/lib/postgresql/16/data}"
LOG_DIR="${WALRUS_PATRONI_LOG_DIR:-/var/log/patroni}"
PATRONI_BIN="${WALRUS_PATRONI_BIN:-/opt/patroni/bin/patroni}"

WAIT_HOSTS="${WALRUS_DCS_WAIT_HOSTS:-dcs1 dcs2 dcs3}"
WAIT_PORT="${WALRUS_DCS_CLIENT_PORT:-2379}"
WAIT_TIMEOUT="${WALRUS_DCS_WAIT_TIMEOUT:-60}"

log() { printf '[walrus/patroni] %s\n' "$*" >&2; }

[ -r "${TMPL}" ] || { log "нет шаблона ${TMPL} - образ собран неверно"; exit 78; }

wait_for_tcp() {
    local host="$1" port="$2" timeout="$3" i=0
    while ! timeout 1 bash -c "echo > /dev/tcp/${host}/${port}" 2>/dev/null; do
        i=$((i + 1))
        if [ "${i}" -ge "${timeout}" ]; then
            log "WARN: ${host}:${port} недоступен ${timeout}s - стартуем без ожидания"
            return 1
        fi
        sleep 1
    done
    return 0
}

#1. каталоги
install -d -o postgres -g postgres -m 0700 "${DATA_DIR}"
install -d -o postgres -g postgres -m 0755 "${LOG_DIR}" /var/run/postgresql

#2. рендер конфигурации
envsubst '${WALRUS_SCOPE} ${WALRUS_NODE_NAME} ${WALRUS_PG_CONNECT_ADDRESS} ${WALRUS_REST_CONNECT_ADDRESS}' \
    < "${TMPL}" > "${CONF}.tmp"
mv "${CONF}.tmp" "${CONF}"
chown postgres:postgres "${CONF}"
chmod 0640 "${CONF}"

log "node=${WALRUS_NODE_NAME} pg=${WALRUS_PG_CONNECT_ADDRESS} api=${WALRUS_REST_CONNECT_ADDRESS}"

#3. ждём DCS
for host in ${WAIT_HOSTS}; do
    wait_for_tcp "${host}" "${WAIT_PORT}" "${WAIT_TIMEOUT}" || true
done

#4. старт
log "старт ${PATRONI_BIN} ${CONF}"
if [ "$(id -u)" = "0" ]; then
    exec gosu postgres "${PATRONI_BIN}" "${CONF}"
fi
exec "${PATRONI_BIN}" "${CONF}"
