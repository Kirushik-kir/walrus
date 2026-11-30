#!/bin/bash
#запуск HAProxy: -W master-worker (корректный SIGTERM), -db не уходить в фон (PID 1 остаётся на процессе)
set -euo pipefail

CONF="${WALRUS_HAPROXY_CONFIG:-/etc/haproxy/haproxy.cfg}"
HAPROXY_BIN="${WALRUS_HAPROXY_BIN:-/usr/sbin/haproxy}"

log() { printf '[walrus/haproxy] %s\n' "$*" >&2; }

[ -r "${CONF}" ] || { log "нет конфигурации ${CONF}"; exit 78; }

install -d -m 0755 /var/lib/haproxy

"${HAPROXY_BIN}" -c -q -f "${CONF}"
log "конфигурация ${CONF} валидна, стартуем"

exec "${HAPROXY_BIN}" -W -db -f "${CONF}" -p /var/lib/haproxy/haproxy.pid
