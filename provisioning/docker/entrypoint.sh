#!/bin/bash
#диспетчер ролей контейнера: роль задаётся первым аргументом CMD в docker-compose.yml
set -euo pipefail

SELF_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"

role="${1:-}"
shift || true

case "${role}" in
    dcs)
        exec "${SELF_DIR}/entrypoint-dcs.sh" "$@"
        ;;
    patroni)
        exec "${SELF_DIR}/entrypoint-patroni.sh" "$@"
        ;;
    haproxy)
        exec "${SELF_DIR}/entrypoint-haproxy.sh" "$@"
        ;;
    shell | bash)
        exec /bin/bash "$@"
        ;;
    *)
        cat >&2 <<'EOF'
walrus: не указана роль контейнера.
  docker run --rm walrus/lab:16 <role>
  role = dcs | patroni | haproxy | shell
EOF
        exit 64
        ;;
esac
