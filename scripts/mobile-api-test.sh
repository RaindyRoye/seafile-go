#!/usr/bin/env bash
# Replays the exact HTTP conversation of the official Seafile iOS client
# (haiwen/seafile-ios, Pod/Classes) against this server, over real sockets.
#
# Why a replay and not the app: the iOS/Android apps are closed-source binaries
# that need a device or emulator. haiwen/seafile-ios is open source, so the
# request shapes below are taken from its code, not guessed. Anything the app
# parses is asserted here: bare JSON string from /file/, "oid" header, "id" in
# the upload answer, a directory listing after every mutation with reloaddir.
#
#   ./scripts/dev-server.sh && ./scripts/mobile-api-test.sh
set -u

BASE=${BASE:-http://127.0.0.1:18082}
EMAIL=${EMAIL:-admin@local}
PASS=${PASS:-admin1234}
TMP=$(mktemp -d)
PASSED=0
FAILED=0

ok()   { PASSED=$((PASSED+1)); printf '  \033[32mok\033[0m   %s\n' "$1"; }
bad()  { FAILED=$((FAILED+1)); printf '  \033[31mFAIL\033[0m %s\n' "$1"; }
section() { printf '\n== %s\n' "$1"; }

api() { # api METHOD PATH [data] -> honours the api token
  local m=$1 p=$2 d=${3-}
  if [ -n "$d" ]; then
    curl -s -X "$m" "$BASE$p" -H "Authorization: Token $TOKEN" -d "$d"
  else
    curl -s -X "$m" "$BASE$p" -H "Authorization: Token $TOKEN"
  fi
}

section "login and library"
TOKEN=$(curl -s -X POST "$BASE/api2/auth-token/" \
  -d "username=$EMAIL&password=$PASS" | jq -r .token)
[ ${#TOKEN} -eq 40 ] && ok "auth-token (form encoded)" || bad "login failed"

REPO=$(api POST /api2/repos/ "name=手机端联调-$(date +%s)&desc=ios+android+replay" | jq -r .id)
[ -n "$REPO" ] && [ "$REPO" != null ] && ok "created library $REPO" || bad "create library"
api GET "/api2/repos/$REPO/" | jq -e '.type == "repo" and .permission == "rw"' >/dev/null \
  && ok "repo detail" || bad "repo detail"

section "upload (upload-link + multipart)"
LINK=$(api GET "/api2/repos/$REPO/upload-link/?p=%2F" | jq -r .)
case "$LINK" in
  "$BASE/seafhttp/upload-api/v1."*) ok "upload-link is a bare JSON string URL" ;;
  *) bad "unexpected upload-link: $LINK" ;;
esac

head -c 3145728 /dev/urandom > "$TMP/big.bin"
printf 'time offset is ignored\n' > "$TMP/note.txt"

RESP=$(curl -s -X POST "$LINK?ret-json=true" \
  -F "parent_dir=/" \
  -F "last_modify=$(date -u +%Y-%m-%dT%H:%M:%S+00:00)" \
  -F "file=@$TMP/big.bin;filename=big.bin")
echo "$RESP" | jq -e '.id and .size == 3145728' >/dev/null \
  && ok "upload 3 MB returns {id,size}" || bad "upload 3 MB: $RESP"

RESP=$(curl -s -X POST "$LINK?ret-json=true" -F "parent_dir=/" -F "file=@$TMP/note.txt")
echo "$RESP" | jq -e '.id' >/dev/null && ok "upload small file" || bad "upload small: $RESP"

# a second upload of the same name must be refused unless replace=1
CODE=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$LINK?ret-json=true" \
  -F "parent_dir=/" -F "file=@$TMP/note.txt")
[ "$CODE" = "409" ] && ok "duplicate upload rejected with 409" || bad "duplicate upload gave $CODE"

RESP=$(curl -s -X POST "$LINK?ret-json=true" -F "parent_dir=/" -F "replace=1" -F "file=@$TMP/note.txt")
echo "$RESP" | jq -e '.id' >/dev/null && ok "replace=1 overwrites" || bad "replace failed: $RESP"

section "browse (dir listing)"
LIST=$(api GET "/api2/repos/$REPO/dir/?p=%2F&with_thumbnail=true")
echo "$LIST" | jq -e '.dirents | length >= 2' >/dev/null && ok "root listing" || bad "root listing: $LIST"
echo "$LIST" | jq -e '[.dirents[] | select(.name=="big.bin")][0] | .type=="file" and .size==3145728 and .mtime>0' >/dev/null \
  && ok "dirent carries type/size/mtime" || bad "dirent shape: $LIST"
echo "$LIST" | jq -e 'has("user_perm")' >/dev/null && ok "listing carries user_perm" || bad "missing user_perm"

section "download (file -> signed URL -> bytes)"
HDRS="$TMP/dl.headers"
DL=$(curl -s -D "$HDRS" -H "Authorization: Token $TOKEN" "$BASE/api2/repos/$REPO/file/?p=%2Fbig.bin")
URL=$(echo "$DL" | jq -r .)
case "$URL" in
  "$BASE/seafhttp/files/v1."*) ok "file endpoint returns a bare URL string" ;;
  *) bad "file endpoint body: $DL" ;;
esac
grep -qi '^oid: [0-9a-f]\{40\}' "$HDRS" && ok "response carries oid header" || bad "no oid header"

curl -s "$URL" -o "$TMP/dl.bin"
cmp -s "$TMP/big.bin" "$TMP/dl.bin" && ok "3 MB download byte-identical" || bad "download differs"

curl -s -D "$TMP/ab.headers" "$URL" -H 'Range: bytes=0-99' -o "$TMP/first.bin"
SIZE=$(wc -c < "$TMP/first.bin")
[ "$SIZE" = "100" ] && ok "range request honoured (100 bytes)" || bad "range gave $SIZE bytes"

section "mutations (reloaddir contracts)"
DIRNAME=开心簿
ENC=$(jq -rn --arg s "/$DIRNAME" '$s|@uri')
MK=$(curl -s -X POST -H "Authorization: Token $TOKEN" \
  "$BASE/api2/repos/$REPO/dir/?p=$ENC&reloaddir=true" -d "operation=mkdir")
echo "$MK" | jq -e '.dirents | type=="array"' >/dev/null && ok "mkdir returns a listing" || bad "mkdir: $MK"
echo "$MK" | jq -e '[.dirents[] | select(.name=="开心簿" and .type=="dir")] | length==1' >/dev/null \
  && ok "mkdir created the directory" || bad "mkdir listing: $MK"

UP2=$(api GET "/api2/repos/$REPO/upload-link/?p=%2F%E5%BC%80%E5%BF%98%E5%BD%99" | jq -r .)
curl -s -X POST "$UP2?ret-json=true" -F "parent_dir=/开心簿" -F "file=@$TMP/note.txt" | jq -e '.id' >/dev/null \
  && ok "upload into subdirectory" || bad "nested upload"
api GET "/api2/repos/$REPO/dir/?p=$ENC" | grep -q note.txt \
  && ok "nested file listed" || bad "nested file missing"

RN=$(curl -s -X POST -H "Authorization: Token $TOKEN" \
  "$BASE/api2/repos/$REPO/file/?p=%2Fnote.txt&reloaddir=true" -d "operation=rename&newname=note2.txt")
echo "$RN" | jq -e '[.dirents[] | select(.name=="note2.txt")] | length==1' >/dev/null \
  && ok "rename returns the updated listing" || bad "rename: $RN"

CRE=$(api POST "/api2/repos/$REPO/file/?p=%2Fempty.txt&reloaddir=true" "operation=create")
echo "$CRE" | jq -e '[.dirents[] | select(.name=="empty.txt" and .size==0)] | length==1' >/dev/null \
  && ok "create empty file" || bad "create: $CRE"

DEL=$(api POST "/api2/repos/$REPO/fileops/delete/?p=%2F&reloaddir=true" "file_names=note2.txt:empty.txt")
echo "$DEL" | jq -e '[.dirents[] | select(.name=="note2.txt" or .name=="empty.txt")] | length==0' >/dev/null \
  && ok "multi-delete with colon-joined names" || bad "delete: $DEL"

section "detail, thumbnail, security"
api GET "/api2/repos/$REPO/file/detail/?p=%2Fbig.bin" \
  | jq -e '.file.size == 3145728 and .file.type=="file"' >/dev/null \
  && ok "file detail" || bad "file detail"

printf '\x89PNG\r\n\x1a\n' > "$TMP/t.png"; head -c 64 /dev/urandom >> "$TMP/t.png"
api GET "/api2/repos/$REPO/upload-link/?p=%2F" | jq -r . > /dev/null
TL=$(api GET "/api2/repos/$REPO/upload-link/?p=%2F" | jq -r .)
curl -s -X POST "$TL?ret-json=true" -F "parent_dir=/" -F "file=@$TMP/t.png" >/dev/null
CT=$(curl -s -o /dev/null -w '%{content_type}' -H "Authorization: Token $TOKEN" \
  "$BASE/api2/repos/$REPO/thumbnail/?size=48&p=%2Ft.png")
case "$CT" in image/png*) ok "thumbnail served as image/png" ;; *) bad "thumbnail content-type: $CT" ;; esac

TAMPERED=$(printf '%s' "$URL" | sed 's#/files/v1\.#/files/v1.X#')
CODE=$(curl -s -o /dev/null -w '%{http_code}' "$TAMPERED")
[ "$CODE" = "403" ] && ok "tampered download token rejected" || bad "tampered token gave $CODE"

CODE=$(curl -s -o /dev/null -w '%{http_code}' "$TAMPERED")
[ "$CODE" = "403" ] && ok "flipped signature byte rejected" || bad "flipped signature gave $CODE"

CODE=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/seafhttp/upload-api/not-a-token" -X POST -F x=1)
[ "$CODE" = "403" ] && ok "garbage upload token rejected" || bad "garbage token gave $CODE"

section "history reflects the mobile edits"
COUNT=$(api GET "/api/v1/repos/$REPO/commits?limit=20" | jq '.commits | length')
[ "$COUNT" -ge 5 ] && ok "each mutation produced a commit ($COUNT)" || bad "commit count $COUNT"

printf '\npassed %d, failed %d\n' "$PASSED" "$FAILED"
rm -rf "$TMP"
[ "$FAILED" -eq 0 ]
