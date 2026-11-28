#!/usr/bin/env bash
# Restart the dev server on a fixed port.
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
DATA="${DATA:-/tmp/sfdata}"
ADDR="${ADDR:-127.0.0.1:18082}"
PIDFILE=/tmp/seafile-server.pid

if [ -f "$PIDFILE" ]; then
  kill "$(cat "$PIDFILE")" 2>/dev/null
  sleep 0.6
fi

cd "$ROOT" || exit 1
go build -o bin/seafile-server ./cmd/seafile-server || exit 1
setsid ./bin/seafile-server serve --data "$DATA" --addr "$ADDR" \
  --admin-email "${ADMIN_EMAIL:-admin@local}" \
  --admin-password "${ADMIN_PASS:-admin1234}" \
  --admin-name 管理员 > /tmp/sfsrv.log 2>&1 < /dev/null &
echo $! > "$PIDFILE"
sleep 1.2
tail -3 /tmp/sfsrv.log
