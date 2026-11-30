#!/bin/bash
#запуск узла DCS в контейнере (без systemd).
#1. определяем состояние bootstrap: new (пустой data-dir) или existing (рестарт контейнера)
#2. рендерим dcs.conf.yml.tmpl -> dcs.conf.yml, подставляя только свои переменные (envsubst со списком)
#3. отдаём процесс DCS под uid dcs через exec, чтобы остаться PID 1-совместимыми
set -euo pipefail

: "${WALRUS_DCS_NAME:?WALRUS_DCS_NAME не задан}"

DATA_DIR="${WALRUS_DCS_DATA_DIR:-/var/lib/dcs}"
CONF_DIR="${WALRUS_DCS_CONFIG_DIR:-/etc/dcs}"
CONF="${CONF_DIR}/dcs.conf.yml"
TMPL="${CONF}.tmpl"
DCS_BIN="${WALRUS_DCS_BIN:-/usr/local/bin/dcs}"

log() { printf '[walrus/dcs] %s\n' "$*" >&2; }

[ -r "${TMPL}" ] || { log "нет шаблона ${TMPL} - образ собран неверно"; exit 78; }

#1. new vs existing: рестарт контейнера не должен ломать bootstrap
if [ -f "${DATA_DIR}/member/snap/db" ]; then
    export WALRUS_DCS_INITIAL_CLUSTER_STATE="existing"
else
    export WALRUS_DCS_INITIAL_CLUSTER_STATE="new"
fi
log "node=${WALRUS_DCS_NAME} initial-cluster-state=${WALRUS_DCS_INITIAL_CLUSTER_STATE}"

#2. каталог данных (именованный volume может быть пустым)
install -d -o dcs -g dcs -m 0700 "${DATA_DIR}"

#3. рендер конфигурации
envsubst '${WALRUS_DCS_NAME} ${WALRUS_DCS_INITIAL_CLUSTER_STATE}' < "${TMPL}" > "${CONF}.tmp"
mv "${CONF}.tmp" "${CONF}"
chown root:dcs "${CONF}"
chmod 0640 "${CONF}"

log "конфигурация: ${CONF}"
log "старт ${DCS_BIN}"

#4. старт
if [ "$(id -u)" = "0" ]; then
    exec gosu dcs "${DCS_BIN}" --config-file "${CONF}"
fi
exec "${DCS_BIN}" --config-file "${CONF}"
