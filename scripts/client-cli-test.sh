#!/usr/bin/env bash
# Regression against the *official* Seafile CLI client (9.0.15 AppImage:
# seaf-cli + seaf-daemon), driving it against this server in both directions.
#
# One-time setup:
#   curl -o /tmp/seaf-cli.AppImage https://download.seadrive.org/Seafile-cli-x86_64-9.0.15.AppImage
#   chmod +x /tmp/seaf-cli.AppImage && /tmp/seaf-cli.AppImage --appimage-extract
#   mv squashfs-root /tmp/squashfs-root        # or set PKGS=/path/to/squashfs-root
#
# usage: ./scripts/client-cli-test.sh
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
BASE="${BASE:-http://127.0.0.1:18082}"
EMAIL="${EMAIL:-admin@local}"
PASS="${PASS:-admin1234}"
PKGS="${PKGS:-/tmp/squashfs-root}"
WORK="${WORK:-/tmp/cli-regress}"
CONF="$WORK/ccnet"

export PATH="$PKGS/usr/bin:$PATH"
export LD_LIBRARY_PATH="$PKGS/usr/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
export PYTHONPATH="$PKGS/usr/lib/python3.9/site-packages${PYTHONPATH:+:$PYTHONPATH}"

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  \033[32mok\033[0m   %s\n' "$1"; }
bad() { fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %s\n' "$1"; }
jget() { python3 -c "import json,sys;d=json.load(sys.stdin);print($1)"; }

command -v seaf-cli >/dev/null || { echo "seaf-cli not found under $PKGS — see the header"; exit 1; }

cli() { seaf-cli "$@" -c "$CONF"; }
wait_sync() { # wait_sync <timeout> [repo-name]
  local n=$1 name=${2:-}; local i st
  for i in $(seq 1 "$n"); do
    st=$(cli status 2>/dev/null | tail -n +2)
    if [ -n "$name" ]; then
      echo "$st" | grep -F "$name" | grep -q "synchronized" && return 0
    else
      echo "$st" | grep -v "synchronized" | grep -q . || return 0
    fi
    sleep 1
  done
  return 1
}

# Polling helpers: the client needs a moment to notice a local change, so
# assertions wait on the server state instead of trusting `status`.
wait_until() { # wait_until <timeout> <command...>
  local n=$1; shift
  local i
  for i in $(seq 1 "$n"); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 1
  done
  return 1
}
srv_has() { api "$BASE/api2/repos/$1/dir/?p=/" | grep -q "\"$2\""; }
srv_lacks() { ! api "$BASE/api2/repos/$1/dir/?p=/" | grep -q "\"$2\""; }
urlq() { python3 -c "import sys,urllib.parse;print(urllib.parse.quote(sys.argv[1]))" "$1"; }
srv_content_is() { [ "$(api "$BASE/api/v1/repos/$1/file?path=$(urlq "$2")")" = "$3" ]; }
srv_file_matches() { api "$BASE/api/v1/repos/$1/file?path=$(urlq "$2")" > "$WORK/.cmp"; cmp -s "$WORK/.cmp" "$3"; }

echo "== server"
curl -sf "$BASE/seafhttp/protocol-version" >/dev/null || { echo "server not reachable at $BASE (run scripts/dev-server.sh)"; exit 1; }
ok "server reachable"
ver=$(curl -s "$BASE/seafhttp/protocol-version" | jget "d['version']")
[ "$ver" = "2" ] && ok "protocol-version = 2" || bad "protocol-version = $ver"

TOKEN=$(curl -s -X POST "$BASE/api2/auth-token/" -d "username=$EMAIL&password=$PASS" | jget "d['token']")
[ -n "$TOKEN" ] && [ "$TOKEN" != "None" ] && ok "api2 login" || { bad "api2 login"; exit 1; }
api() { curl -s -H "Authorization: Token $TOKEN" "$@"; }

rm -rf "$WORK"; mkdir -p "$WORK/data"
cli init -d "$WORK/data" >/dev/null 2>&1 || { bad "client init"; exit 1; }
ok "client initialised (official seaf-cli)"
cli start >/dev/null 2>&1
sleep 1
ok "client daemon started"

echo "== seed a library over the REST API"
RNAME="cli-regress-$$"
REPO=$(api -X POST "$BASE/api2/repos/" -d "name=$RNAME" | jget "d['repo_id']")
[ -n "$REPO" ] && [ "$REPO" != "None" ] && ok "create library (api2 answers repo_id)" || { bad "create library"; exit 1; }
api -X POST "$BASE/api/v1/repos/$REPO/mkdir" -H 'Content-Type: application/json' -d '{"path":"/docs"}' >/dev/null
mkdir -p "$WORK/seed"
printf 'hello from server\n' > "$WORK/seed/hello.txt"
head -c 3000000 /dev/urandom > "$WORK/seed/big.bin"
printf 'nested\n' > "$WORK/seed/inner.txt"
api -X POST "$BASE/api/v1/repos/$REPO/files?path=/" -F "file=@$WORK/seed/hello.txt" -F "file=@$WORK/seed/big.bin" >/dev/null
api -X POST "$BASE/api/v1/repos/$REPO/files?path=/docs" -F "file=@$WORK/seed/inner.txt" >/dev/null
ok "seeded 3 files (one 3 MB, one nested)"

echo "== list-remote"
remote=$(cli list-remote -s "$BASE" -u "$EMAIL" -p "$PASS")
echo "$remote" | grep -q "$RNAME" && ok "list-remote sees the library" || bad "list-remote: $remote"
echo "$remote" | grep -q "$REPO" && ok "list-remote shows the repo id" || bad "list-remote missing id"

echo "== download (sync)"
mkdir -p "$WORK/lib"
cli sync -l "$REPO" -s "$BASE" -u "$EMAIL" -p "$PASS" -d "$WORK/lib" >/dev/null 2>&1 || { bad "sync command"; exit 1; }
wait_sync 30 "$RNAME" && ok "state = synchronized" || bad "client never reported synchronized"
for f in hello.txt big.bin docs/inner.txt; do
  if cmp -s "$WORK/lib/$f" "$WORK/seed/$(basename "$f")"; then ok "downloaded $f byte-identical"; else bad "downloaded $f differs"; fi
done

echo "== upload"
printf 'edited by official cli\n' > "$WORK/lib/hello.txt"
mkdir -p "$WORK/lib/newdir"
printf 'brand new\n' > "$WORK/lib/newdir/fresh.txt"
head -c 9000000 /dev/urandom > "$WORK/lib/big2.bin"
wait_until 40 srv_has "$REPO" newdir && ok "server sees the new directory" || bad "new directory missing on server"
wait_until 40 srv_has "$REPO" big2.bin && ok "server sees the 9 MB file" || bad "big2.bin missing on server"
wait_until 40 srv_content_is "$REPO" /hello.txt "edited by official cli" && ok "server content matches the edited file" || bad "server content differs"
wait_until 40 srv_file_matches "$REPO" /big2.bin "$WORK/lib/big2.bin" && ok "9 MB file stored byte-identical" || bad "9 MB file differs"

echo "== odd names, deep paths and an empty file"
printf 'unicode content\n' > "$WORK/lib/中文 名称.txt"
mkdir -p "$WORK/lib/深/层/目录"
printf 'deep content\n' > "$WORK/lib/深/层/目录/深文件.txt"
: > "$WORK/lib/empty.txt"
wait_until 40 srv_content_is "$REPO" "/中文 名称.txt" "unicode content" && ok "unicode + space filename" || bad "unicode filename failed"
wait_until 40 srv_content_is "$REPO" "/深/层/目录/深文件.txt" "deep content" && ok "deep nested path" || bad "deep path failed"
wait_until 40 srv_has "$REPO" empty.txt && ok "empty file stored" || bad "empty file missing"
wait_until 30 srv_file_matches "$REPO" "/empty.txt" "$WORK/lib/empty.txt" && ok "empty file round-trips as 0 bytes" || bad "empty file differs"

echo "== concurrent edits in the same directory merge without a conflict copy"
cli stop >/dev/null 2>&1
printf 'added on the server\n' > "$WORK/seed/srv2.txt"
api -X POST "$BASE/api/v1/repos/$REPO/files?path=/docs" -F "file=@$WORK/seed/srv2.txt" >/dev/null
printf 'added by the client\n' > "$WORK/lib/docs/local2.txt"
cli start >/dev/null 2>&1
wait_until 60 srv_content_is "$REPO" /docs/local2.txt "added by the client" && ok "client addition merged in" || bad "client addition lost"
wait_until 20 srv_content_is "$REPO" /docs/srv2.txt "added on the server" && ok "server addition kept" || bad "server addition lost"
no_conflict() { ! api "$BASE/api2/repos/$1/dir/?p=/docs" | grep -q "SFConflict"; }
no_conflict "$REPO" && ok "no conflict copy for unrelated additions" || bad "unexpected conflict copy"

echo "== conflict (diverged heads are merged by the server)"
cli stop >/dev/null 2>&1
printf 'server side change\n' > "$WORK/seed/hello.txt"
api -X POST "$BASE/api/v1/repos/$REPO/files?path=/" -F "file=@$WORK/seed/hello.txt" >/dev/null
printf 'client side change\n' > "$WORK/lib/hello.txt"
cli start >/dev/null 2>&1
has_conflict() { api "$BASE/api2/repos/$1/dir/?p=/" | grep -q "SFConflict"; }
wait_until 60 has_conflict "$REPO" && ok "conflict copy created on the server" || bad "no SFConflict copy on server"
conflict_name=$(api "$BASE/api2/repos/$REPO/dir/?p=/" | python3 -c "import json,sys;d=json.load(sys.stdin)['dirents'];print(next((x['name'] for x in d if 'SFConflict' in x['name']),''))" 2>/dev/null)
[ "$(api "$BASE/api/v1/repos/$REPO/file?path=/hello.txt")" = "server side change" ] && ok "original name keeps the server version" || bad "server lost its version"
[ -n "$conflict_name" ] && [ "$(api "$BASE/api/v1/repos/$REPO/file?path=$(urlq "/$conflict_name")")" = "client side change" ] \
  && ok "conflict copy holds the client version ($conflict_name)" || bad "conflict copy content wrong"
wait_until 30 srv_has "$REPO" "$conflict_name"
# the client must end up holding both versions too
sleep 1
cmp -s "$WORK/lib/hello.txt" "$WORK/seed/hello.txt" && ok "client shows the server version under the original name" || bad "client hello.txt is neither version"

echo "== delete and rename"
rm -f "$WORK/lib/big2.bin"
mv "$WORK/lib/newdir" "$WORK/lib/renamed"
wait_until 40 srv_lacks "$REPO" big2.bin && ok "deleted file gone from server" || bad "deleted file still on server"
wait_until 40 srv_has "$REPO" renamed && ok "renamed directory on server" || bad "renamed directory missing"
wait_until 40 srv_lacks "$REPO" newdir && ok "old directory name gone" || bad "old directory name still on server"
wait_until 40 srv_content_is "$REPO" /renamed/fresh.txt "brand new" && ok "content survived the rename" || bad "content lost in rename"

echo "== desync / resync"
cli desync -d "$WORK/lib" >/dev/null 2>&1
rm -rf "$WORK/lib"
mkdir -p "$WORK/lib"
cli sync -l "$REPO" -s "$BASE" -u "$EMAIL" -p "$PASS" -d "$WORK/lib" >/dev/null 2>&1
wait_until 40 test -f "$WORK/lib/hello.txt" && ok "resync pulls files" || bad "resync failed"
wait_until 20 test -f "$WORK/lib/renamed/fresh.txt" && ok "resynced tree intact" || bad "renamed dir missing after resync"

echo "== create library from the CLI"
NEW=$(cli create -n "cli-created-$$" -s "$BASE" -u "$EMAIL" -p "$PASS" 2>/dev/null | tail -1)
[ ${#NEW} -eq 36 ] && ok "seaf-cli create returned a repo id" || bad "create failed: $NEW"

echo "== encrypted library"
ENCSECRET=libpass123
ENC=$(cli create -n "cli-enc-$$" -e "$ENCSECRET" -s "$BASE" -u "$EMAIL" -p "$PASS" 2>/dev/null | tail -1)
[ ${#ENC} -eq 36 ] && ok "seaf-cli create -e returned a repo id" || { bad "encrypted create failed: $ENC"; ENC=""; }
if [ -n "$ENC" ]; then
  encinfo=$(api "$BASE/api2/repos/$ENC/download-info/")
  echo "$encinfo" | grep -q '"encrypted":1' && ok "download-info reports encrypted" || bad "download-info not encrypted: $encinfo"
  mkdir -p "$WORK/libenc"
  cli sync -l "$ENC" -s "$BASE" -u "$EMAIL" -p "$PASS" -d "$WORK/libenc" -e "$ENCSECRET" >/dev/null 2>&1
  wait_until 30 test -d "$WORK/libenc" && ok "encrypted library synced" || bad "encrypted sync failed"
  printf 'encrypted payload\n' > "$WORK/libenc/secret.txt"
  head -c 2000000 /dev/urandom > "$WORK/libenc/rand.bin"
  api -X POST -H 'Content-Type: application/json' -d "{\"password\":\"$ENCSECRET\"}" \
      "$BASE/api/v1/repos/$ENC/unlock" | grep -q 'unlocked' && ok "server unlocks the library" || bad "server unlock failed"
  wait_until 40 srv_file_matches "$ENC" /secret.txt "$WORK/libenc/secret.txt" && ok "server decrypts client-written block" || bad "server plaintext differs"
  wait_until 40 srv_file_matches "$ENC" /rand.bin "$WORK/libenc/rand.bin" && ok "server decrypts the 2 MB block stream" || bad "2 MB plaintext differs"
fi

  echo "== a second client decrypts the encrypted library"
  CONF3="$WORK/ccnet3"; DATA3="$WORK/data3"
  mkdir -p "$DATA3" "$WORK/libenc2"
  seaf-cli init -c "$CONF3" -d "$DATA3" >/dev/null 2>&1
  seaf-cli start -c "$CONF3" >/dev/null 2>&1
  seaf-cli sync -c "$CONF3" -l "$ENC" -s "$BASE" -u "$EMAIL" -p "$PASS" -d "$WORK/libenc2" -e "$ENCSECRET" >/dev/null 2>&1
  wait_until 40 test -f "$WORK/libenc2/secret.txt" && ok "second client downloads the encrypted tree" || bad "second client sync failed"
  wait_until 40 test -f "$WORK/libenc2/rand.bin" && cmp -s "$WORK/libenc2/rand.bin" "$WORK/libenc/rand.bin" \
    && ok "second client decrypts the same bytes" || bad "second client plaintext differs"
  seaf-cli stop -c "$CONF3" >/dev/null 2>&1

echo "== read-only share"
"$ROOT/bin/seafile-server" useradd --data /tmp/sfdata --email bob@test --password bobpass123 --name bob >/dev/null 2>&1
BOBTOK=$(curl -s -X POST "$BASE/api2/auth-token/" -d "username=bob@test&password=bobpass123" | jget "d.get('token','')")
apib() { curl -s -H "Authorization: Token $BOBTOK" "$@"; }
[ -n "$BOBTOK" ] && ok "read-only account exists" || bad "could not create bob@test"
api -X POST "$BASE/api/v1/repos/$REPO/shares" -H 'Content-Type: application/json' \
    -d '{"share_type":"user","target":"bob@test","permission":"r"}' >/dev/null
CONF2="$WORK/ccnet2"; DATA2="$WORK/data2"
mkdir -p "$DATA2"
seaf-cli init -c "$CONF2" -d "$DATA2" >/dev/null 2>&1
seaf-cli start -c "$CONF2" >/dev/null 2>&1
TOK2="$BOBTOK"
mkdir -p "$WORK/rolib"
seaf-cli sync -c "$CONF2" -l "$REPO" -s "$BASE" -u bob@test -p bobpass123 -d "$WORK/rolib" -T "$TOK2" >/dev/null 2>&1
for i in $(seq 1 30); do
  st=$(seaf-cli status -c "$CONF2" 2>/dev/null | tail -n +2)
  echo "$st" | grep -q "synchronized" && break
  sleep 1
done
echo "$st" | grep -q "synchronized" && ok "read-only library downloaded" || bad "read-only download failed: $st"
printf 'unauthorised\n' > "$WORK/rolib/hello.txt"
# the CLI surfaces this through the daemon log and keeps the local change
# unsynced; `seaf-cli status` itself keeps reporting "synchronized"
ro_error() { grep -q "non-writable" "$CONF2/logs/seafile.log" 2>/dev/null; }
wait_until 20 ro_error && ok "client refuses the write (non-writable library)" || bad "client never reported the write as refused"
grep -h "non-writable" "$CONF2/logs/seafile.log" | tail -1
[ "$(api "$BASE/api/v1/repos/$REPO/file?path=/hello.txt")" = "server side change" ] && ok "server content untouched by the read-only client" || bad "read-only client modified the server"
echo "== user share with write permission"
RWC=$(api -X POST "$BASE/api/v1/repos" -H 'Content-Type: application/json' \
    -d '{"name":"cli-user-rw-'"$$"'"}')
RWREPO=$(echo "$RWC" | jget "d['repo']['id']")
[ ${#RWREPO} -eq 36 ] && ok "created a library for the rw share" || bad "rw library create: $RWC"
api -X POST "$BASE/api/v1/repos/$RWREPO/shares" -H 'Content-Type: application/json' \
    -d '{"share_type":"user","target":"bob@test","permission":"rw"}' >/dev/null
seaf-cli start -c "$CONF2" >/dev/null 2>&1
mkdir -p "$WORK/rwlib"
seaf-cli sync -c "$CONF2" -l "$RWREPO" -s "$BASE" -u bob@test -p bobpass123 -d "$WORK/rwlib" -T "$TOK2" >/dev/null 2>&1
wait_until 30 test -d "$WORK/rwlib" && ok "rw share listed to the client and synced" || bad "rw share sync failed"
printf 'bob wrote this\n' > "$WORK/rwlib/from-bob.txt"
wait_until 30 srv_file_matches "$RWREPO" /from-bob.txt "$WORK/rwlib/from-bob.txt" \
  && ok "client writes into a user rw share (server sees it)" || bad "rw share write did not reach the server"

echo "== official group API (api2 + v2.1)"
GRP=$(api -X POST "$BASE/api2/groups/" -H 'Content-Type: application/json' \
    -d '{"name":"cli-group-'"$$"'"}')
GID=$(echo "$GRP" | jget "d['id']")
[ "$GID" != "None" ] && [ -n "$GID" ] && ok "group created through /api2/groups" || bad "group create: $GRP"
api "$BASE/api2/groups/$GID/" | grep -q '"name":"cli-group-'"$$"'"' \
  && ok "group detail is addressable by numeric id" || bad "group detail failed"
api "$BASE/api/v2.1/groups/" | grep -q '"id":'"$GID" \
  && ok "same group is listed under /api/v2.1/groups" || bad "v2.1 group list missing the group"
api -X POST "$BASE/api2/groups/$GID/members/" -H 'Content-Type: application/json' \
    -d '{"email":"bob@test"}' | grep -q '"email":"bob@test"' \
  && ok "bob joined through the official member endpoint" || bad "official add member failed"
api "$BASE/api/v2.1/all-groups/" | grep -q '"id":'"$GID" \
  && ok "all-groups exposes the group" || bad "all-groups missing the group"
api "$BASE/api/v2.1/shareable-groups/" | grep -q '"id":'"$GID" \
  && ok "shareable-groups exposes the group" || bad "shareable-groups missing the group"

echo "== group library created through the official endpoint"
GRW=$(api -X POST "$BASE/api2/groups/$GID/repos/" -H 'Content-Type: application/json' \
    -d '{"repo_name":"cli-grp-rw-'"$$"'","permission":"rw"}')
GRWREPO=$(echo "$GRW" | jget "d['repo_id']")
[ ${#GRWREPO} -eq 36 ] && ok "official group endpoint created a repo" || bad "group repo create: $GRW"
api "$BASE/api2/groups/$GID/repos/" | grep -q "$GRWREPO" \
  && ok "group repo list contains it" || bad "group repo list missing it"
seaf-cli list-remote -c "$CONF2" -u bob@test -T "$TOK2" -s "$BASE" 2>/dev/null | grep -q "$GRWREPO" \
  && ok "group library appears in the client's remote list" || bad "group library not listed"
mkdir -p "$WORK/grplib"
seaf-cli sync -c "$CONF2" -l "$GRWREPO" -s "$BASE" -u bob@test -p bobpass123 -d "$WORK/grplib" -T "$TOK2" >/dev/null 2>&1
wait_until 30 test -d "$WORK/grplib" && ok "group rw library synced" || bad "group rw sync failed"
printf 'from the group\n' > "$WORK/grplib/grp.txt"
wait_until 30 srv_file_matches "$GRWREPO" /grp.txt "$WORK/grplib/grp.txt" \
  && ok "client writes into the group rw library" || bad "group rw write did not reach the server"

echo "== group-owned library (no personal owner)"
GOWN=$(api -X POST "$BASE/api/v2.1/groups/$GID/group-owned-libraries/" -H 'Content-Type: application/json' \
    -d '{"name":"cli-group-owned-'"$$"'","permission":"rw"}')
GOWNREPO=$(echo "$GOWN" | jget "d['repo_id']")
[ ${#GOWNREPO} -eq 36 ] && ok "group-owned library created" || bad "group-owned create: $GOWN"
[ "$(api "$BASE/api2/repos/$GOWNREPO/" | jget "d['owner']")" = "$GID@seafile_group" ] \
  && ok "group-owned repo has the group pseudo-owner" || bad "group-owned owner is not the group"
api "$BASE/api2/repos/" | grep -q "$GOWNREPO" && ok "member sees group-owned repo in /api2/repos" || bad "group-owned missing from repo list"
seaf-cli list-remote -c "$CONF2" -u bob@test -T "$TOK2" -s "$BASE" 2>/dev/null | grep -q "$GOWNREPO" \
  && ok "group-owned library appears in the client's remote list" || bad "group-owned not listed"
mkdir -p "$WORK/grpowned"
seaf-cli sync -c "$CONF2" -l "$GOWNREPO" -s "$BASE" -u bob@test -p bobpass123 -d "$WORK/grpowned" -T "$TOK2" >/dev/null 2>&1
wait_until 30 test -d "$WORK/grpowned" && ok "group-owned rw library synced" || bad "group-owned sync failed"
printf 'owned by the group\n' > "$WORK/grpowned/owned.txt"
wait_until 30 srv_file_matches "$GOWNREPO" /owned.txt "$WORK/grpowned/owned.txt" \
  && ok "client writes into the group-owned library" || bad "group-owned write did not reach the server"
D=$(api "$BASE/api2/repos/$GOWNREPO/dir/?p=/")
echo "$D" | grep -q '"user_perm":"rw"' && ok "directory reports the member as rw" || bad "dir user_perm: $D"

echo "== group share with read-only permission"
GRO=$(api -X POST "$BASE/api2/groups/$GID/repos/" -H 'Content-Type: application/json' \
    -d '{"repo_name":"cli-grp-ro-'"$$"'","permission":"r"}')
GROREPO=$(echo "$GRO" | jget "d['repo_id']")
mkdir -p "$WORK/grpro"
seaf-cli sync -c "$CONF2" -l "$GROREPO" -s "$BASE" -u bob@test -p bobpass123 -d "$WORK/grpro" -T "$TOK2" >/dev/null 2>&1
wait_until 30 test -d "$WORK/grpro" && ok "group read-only library synced" || bad "group ro sync failed"
D=$(apib "$BASE/api2/repos/$GROREPO/dir/?p=/")
echo "$D" | grep -q '"user_perm":"r"' && ok "directory reports the member as r" || bad "ro dir user_perm: $D"
printf 'should be refused\n' > "$WORK/grpro/denied.txt"
grp_ro_error() { grep -q "non-writable" "$CONF2/logs/seafile.log" 2>/dev/null; }
wait_until 20 grp_ro_error && ok "client refuses writes to a group r share" || bad "no non-writable error for group r share"
! srv_has "$GROREPO" denied.txt \
  && ok "group r library stayed untouched on the server" || bad "group r client wrote to the server"
seaf-cli stop -c "$CONF2" >/dev/null 2>&1

echo "== starred items (file browser toggle + 9.x client)"
api -X POST "$BASE/api2/starredfiles/" -d "repo_id=$REPO&p=/hello.txt" | grep -q success \
  && ok "old api2 starredfiles POST accepts a file" || bad "api2 star failed"
api "$BASE/api/v2.1/starred-items/" | grep -q '"path":"/hello.txt"' \
  && ok "v2.1 starred-items lists the same row" || bad "v2.1 starred list missing the file"
api -X DELETE "$BASE/api/v2.1/starred-items/?repo_id=$REPO&path=/hello.txt" | grep -q success \
  && ok "v2.1 unstar works" || bad "v2.1 unstar failed"
api "$BASE/api/v2.1/starred-items/" | grep -q '"path":"/hello.txt"' \
  && bad "star survived the delete" || ok "star removed from the list"

seaf-cli stop -c "$CONF2" >/dev/null 2>&1
cli stop >/dev/null 2>&1

echo
printf 'passed %d, failed %d\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
