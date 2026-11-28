#!/usr/bin/env bash
# Real-client compatibility test: drives the *official* Seafile client
# (seaf-daemon 8.0.5 + seaf-cli) against this server, both directions.
#
# One-time setup (deb packages are unpacked locally, no system install needed):
#   cd /tmp/pkgs && apt-get download seafile-cli seafile-daemon python3-seafile \
#       libjansson4 libsearpc1 libevent-pthreads-2.1-7
#   for d in *.deb; do dpkg-deb -x "$d" root; done
#   curl -sL https://codeload.github.com/haiwen/libsearpc/tar.gz/refs/heads/master | tar xz
#   cp -r libsearpc-master/pysearpc /tmp/pkgs/root/usr/lib/python3/dist-packages/
#
# usage: ./scripts/client-sync-test.sh [repo-id]
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
BASE="${BASE:-http://127.0.0.1:18082}"
EMAIL="${EMAIL:-admin@local}"
PASS="${PASS:-admin1234}"
PKGS="${PKGS:-/tmp/pkgs/root}"
WORK="${WORK:-/tmp/seaf-client-test}"
HOME_DIR="$WORK/ccnet"

export PATH="$PKGS/usr/bin:$PATH"
export LD_LIBRARY_PATH="$PKGS/usr/lib/x86_64-linux-gnu:${LD_LIBRARY_PATH:-}"
export PYTHONPATH="$PKGS/usr/lib/python3/dist-packages:${PYTHONPATH:-}"

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  \033[32mok\033[0m   %s\n' "$1"; }
bad() { fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %s\n' "$1"; }

command -v seaf-cli >/dev/null || { echo "seaf-cli not found under $PKGS — see the header for setup"; exit 1; }

api() { curl -s -H "Authorization: Token $TOKEN" "$@"; }

echo "== server"
curl -sf "$BASE/seafhttp/protocol-version" >/dev/null || { echo "server not reachable at $BASE (run scripts/dev-server.sh)"; exit 1; }
ok "server reachable"
check=$(curl -s "$BASE/seafhttp/protocol-version" | jq -r .version)
[ "$check" = "2" ] && ok "protocol-version = 2" || bad "protocol-version = $check"

TOKEN=$(curl -s -X POST "$BASE/api2/auth-token/" -d "username=$EMAIL&password=$PASS" | jq -r .token)
[ -n "$TOKEN" ] && [ "$TOKEN" != "null" ] && ok "api2 login" || { bad "api2 login"; exit 1; }

if [ $# -ge 1 ]; then
  REPO="$1"
else
  echo "== seed a library over the web API"
  REPO=$(api -X POST "$BASE/api2/repos/" -d "name=client-test-$(date +%s)" | jq -r .id)
  [ -n "$REPO" ] && ok "created library" || { bad "create library"; exit 1; }
  mkdir -p "$WORK/seed/docs"
  printf 'hello from server\n' > "$WORK/seed/hello.txt"
  head -c 3000000 /dev/urandom > "$WORK/seed/big.bin"
  printf 'nested\n' > "$WORK/seed/docs/inner.txt"
  api -X POST "$BASE/api/v1/repos/$REPO/mkdir" -H 'Content-Type: application/json' \
      -d '{"path":"/docs"}' >/dev/null
  api -X POST "$BASE/api/v1/repos/$REPO/files?path=/" \
      -F "file=@$WORK/seed/hello.txt" -F "file=@$WORK/seed/big.bin" >/dev/null
  api -X POST "$BASE/api/v1/repos/$REPO/files?path=/docs" \
      -F "file=@$WORK/seed/docs/inner.txt" >/dev/null
  ok "seeded 3 files (one 3 MB)"
fi

echo "== official client: clone"
rm -rf "$WORK/ccnet" "$WORK/seafile" "$WORK/ccnet"
mkdir -p "$WORK/ccnet" "$WORK/seafile"
export HOME="$HOME_DIR"
seaf-cli init -d "$WORK/seafile" >/dev/null 2>&1
seaf-cli start >/dev/null 2>&1
sleep 2

seaf-cli download -l "$REPO" -s "$BASE" -d "$WORK/seafile" -u "$EMAIL" -p "$PASS" >/dev/null 2>&1

# poll for the actual payload instead of trusting the status label: the daemon
# can report "synchronized" before the worktree has been populated
LIBDIR=$(ls -d "$WORK/seafile"/*/ 2>/dev/null | grep -v seafile-data | head -1)
for i in $(seq 1 40); do
  if [ -n "$LIBDIR" ] && [ -f "$LIBDIR/big.bin" ] && cmp -s "$WORK/seed/big.bin" "$LIBDIR/big.bin"; then
    break
  fi
  sleep 1
done
if [ -n "$LIBDIR" ] && cmp -s "$WORK/seed/big.bin" "$LIBDIR/big.bin"; then
  ok "client finished cloning"
else
  bad "clone incomplete after 40s"
fi

echo "== download direction"
if [ -z "$LIBDIR" ]; then
  bad "library folder missing"
else
  cmp -s "$WORK/seed/big.bin" "$LIBDIR/big.bin" && ok "3 MB file byte-identical" || bad "3 MB file differs"
  cmp -s "$WORK/seed/hello.txt" "$LIBDIR/hello.txt" && ok "small file byte-identical" || bad "small file differs"
  cmp -s "$WORK/seed/docs/inner.txt" "$LIBDIR/docs/inner.txt" && ok "nested file byte-identical" || bad "nested file differs"
fi

echo "== upload direction"
printf 'edited by the official client\n' >> "$LIBDIR/hello.txt"
printf 'brand new file\n' > "$LIBDIR/client-new.txt"
# the daemon watches the worktree with inotify; give it a beat to notice
sleep 2
prev=$(api "$BASE/api/v1/repos/$REPO/status" | jq -r .repo.head)
for i in $(seq 1 40); do
  head=$(api "$BASE/api/v1/repos/$REPO/status" | jq -r .repo.head)
  body=$(api "$BASE/api/v1/repos/$REPO/file?path=/hello.txt")
  case "$body" in *"edited by the official client"*) break ;; esac
  sleep 1
done
case "$body" in
  *"edited by the official client"*) ok "edit reached the server" ;;
  *) bad "edit did not reach the server" ;;
esac
names=$(api "$BASE/api/v1/repos/$REPO/dir?path=/" | jq -r '[.entries[].name] | join(",")')
case "$names" in *client-new.txt*) ok "new file reached the server" ;; *) bad "new file missing" ;; esac

echo "== client history"
api "$BASE/api/v1/repos/$REPO/commits?limit=5" | jq -r '.commits[].desc' | head -3 | sed 's/^/     /'

seaf-cli stop >/dev/null 2>&1
echo
printf 'passed %d, failed %d\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
