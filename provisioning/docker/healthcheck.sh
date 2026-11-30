#!/bin/bash
#healthcheck контейнера, роль берётся из WALRUS_ROLE:
#dcs     - http /health локального клиентского порта
#patroni - REST API /health (200 только когда PostgreSQL поднят)
#haproxy - stats-страница
set -uo pipefail

role="${WALRUS_ROLE:-unknown}"

case "${role}" in
    dcs)
        exec curl -fsS --max-time 3 "http://127.0.0.1:${WALRUS_DCS_CLIENT_PORT:-2379}/health" >/dev/null 2>&1
        ;;
    patroni)
        exec curl -fsS --max-time 3 "http://127.0.0.1:${WALRUS_REST_PORT:-8008}/health" >/dev/null 2>&1
        ;;
    haproxy)
        exec curl -fsS --max-time 3 "http://127.0.0.1:${WALRUS_HAPROXY_STATS_PORT:-7000}/" >/dev/null 2>&1
        ;;
    *)
        echo "healthcheck: неизвестная роль '${role}'" >&2
        exit 1
        ;;
esac
