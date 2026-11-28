#!/usr/bin/env bash
# End-to-end API check against a running server.
# usage: ./scripts/e2e.sh [base-url]
set -uo pipefail
BASE="${1:-http://127.0.0.1:18082}"
EMAIL="${EMAIL:-admin@local}"
PASS="${PASS:-admin1234}"
pass=0; fail=0
ok()   { pass=$((pass+1)); printf '  \033[32mok\033[0m   %s\n' "$1"; }
bad()  { fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %s\n' "$1"; }
check(){ if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (got '$2', want '$3')"; fi; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

echo "== auth"
LOGIN=$(curl -s -X POST "$BASE/api/v1/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"$EMAIL\",\"password\":\"$PASS\"}")
TOKEN=$(jq -r '.token // empty' <<<"$LOGIN")
[ -n "$TOKEN" ] && ok "login" || { bad "login"; exit 1; }
H="Authorization: Bearer $TOKEN"

check "me" "$(curl -s "$BASE/api/v1/me" -H "$H" | jq -r .email)" "$EMAIL"
check "wrong password rejected" \
  "$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/api/v1/auth/login" \
     -H 'Content-Type: application/json' -d "{\"email\":\"$EMAIL\",\"password\":\"nope1234\"}")" "401"

echo "== repo"
REPO=$(curl -s -X POST "$BASE/api/v1/repos" -H "$H" -H 'Content-Type: application/json' \
  -d '{"name":"e2e-'$RANDOM'","desc":"e2e"}' | jq -r '.repo.id // empty')
[ -n "$REPO" ] && ok "create repo" || { bad "create repo"; exit 1; }

check "new library has a 40-hex head" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/status" -H "$H" | jq -r '.repo.head | length')" "40"
check "empty dir listing" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/" -H "$H" | jq -r '.entries | length')" "0"

echo "== upload"
head -c 3000000 /dev/urandom > "$TMP/big.bin"
printf 'hello seafile\n' > "$TMP/note.txt"
curl -s -X PUT "$BASE/api/v1/repos/$REPO/file?path=/&name=big.bin" -H "$H" \
  --data-binary @"$TMP/big.bin" -o /dev/null
curl -s -X PUT "$BASE/api/v1/repos/$REPO/file?path=/&name=note.txt" -H "$H" \
  --data-binary @"$TMP/note.txt" -o /dev/null
check "two entries" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/" -H "$H" | jq -r '.entries | length')" "2"
check "library size counted" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/status" -H "$H" | jq -r '.repo.size')" "3000014"

echo "== multipart upload + nested mkdir"
printf 'a\n' > "$TMP/a.txt"; printf 'b\n' > "$TMP/b.txt"
curl -s -X POST "$BASE/api/v1/repos/$REPO/mkdir" -H "$H" -H 'Content-Type: application/json' \
  -d '{"path":"/docs/2026"}' -o /dev/null
curl -s -X POST "$BASE/api/v1/repos/$REPO/files?path=/docs/2026" -H "$H" \
  -F "file=@$TMP/a.txt" -F "file=@$TMP/b.txt" -o /dev/null
check "nested dir created" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/docs" -H "$H" | jq -r '[.entries[].name] | join(",")')" "2026"
check "nested dir has 2 files" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/docs/2026" -H "$H" | jq -r '.entries | length')" "2"
check "multipart batch lands as one commit" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/commits?limit=1" -H "$H" | jq -r '.commits[0].desc')" \
  "Upload 2 files (a.txt +1 more)"
check "same-path mkdir is a no-op" \
  "$(curl -s -X POST "$BASE/api/v1/repos/$REPO/mkdir" -H "$H" -H 'Content-Type: application/json' \
     -d '{"path":"/docs/2026"}' | jq -r .changed)" "false"

echo "== download"
curl -s "$BASE/api/v1/repos/$REPO/file?path=/big.bin" -H "$H" -o "$TMP/out.bin"
cmp -s "$TMP/big.bin" "$TMP/out.bin" && ok "full download matches" || bad "full download differs"

RANGE_CODE=$(curl -s -o "$TMP/part.bin" -w '%{http_code}' -H "$H" -H 'Range: bytes=100-199' \
  "$BASE/api/v1/repos/$REPO/file?path=/big.bin")
check "range status" "$RANGE_CODE" "206"
check "range bytes" "$(stat -c%s "$TMP/part.bin")" "100"
check "range content" "$(md5sum < "$TMP/part.bin" | cut -d' ' -f1)" \
  "$(dd if="$TMP/big.bin" bs=1 skip=100 count=100 2>/dev/null | md5sum | cut -d' ' -f1)"
check "suffix range" \
  "$(curl -s -H "$H" -H 'Range: bytes=-14' "$BASE/api/v1/repos/$REPO/file?path=/note.txt" | tr -d '\n')" \
  "hello seafile"
check "out-of-range rejected" \
  "$(curl -s -o /dev/null -w '%{http_code}' -H "$H" -H 'Range: bytes=99999999-' \
     "$BASE/api/v1/repos/$REPO/file?path=/note.txt")" "416"

echo "== rename / move / history / restore"
curl -s -X POST "$BASE/api/v1/repos/$REPO/rename" -H "$H" -H 'Content-Type: application/json' \
  -d '{"from":"/note.txt","to":"/note-renamed.txt"}' -o /dev/null
check "rename visible" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/" -H "$H" | jq -r '[.entries[].name] | index("note-renamed.txt") != null')" "true"

curl -s -X POST "$BASE/api/v1/repos/$REPO/rename" -H "$H" -H 'Content-Type: application/json' \
  -d '{"from":"/note-renamed.txt","to":"/docs/moved.txt"}' -o /dev/null
check "move across directories" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/docs" -H "$H" | jq -r '[.entries[].name] | index("moved.txt") != null')" "true"

printf 'version two\n' > "$TMP/v2.txt"
curl -s -X PUT "$BASE/api/v1/repos/$REPO/file?path=/docs&name=moved.txt" -H "$H" \
  --data-binary @"$TMP/v2.txt" -o /dev/null
VER=$(curl -s "$BASE/api/v1/repos/$REPO/history?path=/docs/moved.txt" -H "$H" | jq -r '.versions[-1].commit')
[ -n "$VER" ] && ok "history lists old version" || bad "history empty"

curl -s -X POST "$BASE/api/v1/repos/$REPO/restore" -H "$H" -H 'Content-Type: application/json' \
  -d "{\"path\":\"/docs/moved.txt\",\"commit\":\"$VER\"}" -o /dev/null
check "restored content" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/file?path=/docs/moved.txt" -H "$H" | tr -d '\n')" "hello seafile"
check "history has 3 versions" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/history?path=/docs/moved.txt" -H "$H" | jq -r '.versions | length')" "3"
check "download an old version by commit" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/file?path=/docs/moved.txt&commit=$VER" -H "$H" | tr -d '\n')" "hello seafile"

printf 'unrelated\n' > "$TMP/other.txt"
curl -s -X PUT "$BASE/api/v1/repos/$REPO/file?path=/&name=other.txt" -H "$H" \
  --data-binary @"$TMP/other.txt" -o /dev/null
check "unrelated commit adds no history row" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/history?path=/docs/moved.txt" -H "$H" | jq -r '.versions | length')" "3"

echo "== delete"
curl -s -X DELETE "$BASE/api/v1/repos/$REPO/entry?path=/big.bin" -H "$H" -o /dev/null
check "file deleted" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/" -H "$H" | jq -r '[.entries[].name] | index("big.bin") == null')" "true"
curl -s -X DELETE "$BASE/api/v1/repos/$REPO/entry?path=/docs" -H "$H" -o /dev/null
check "recursive dir delete leaves only the unrelated file" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/dir?path=/" -H "$H" | jq -r '[.entries[].name] | join(",")')" "other.txt"
check "deleting a missing path is 404" \
  "$(curl -s -o /dev/null -w '%{http_code}' -X DELETE "$BASE/api/v1/repos/$REPO/entry?path=/nope" -H "$H")" "404"

echo "== recycle bin"
check "deleted entries are in the bin" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/trash" -H "$H" | jq -r '[.entries[].name] | sort | join(",")')" "big.bin,docs"
BIGID=$(curl -s "$BASE/api/v1/repos/$REPO/trash" -H "$H" | jq -r '[.entries[] | select(.name=="big.bin")][0].id')
check "bin entry keeps the deleted size" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/trash" -H "$H" | jq -r '[.entries[] | select(.id==$x)][0].size' --arg x "$BIGID")" "3000000"
check "restore brings the file back" \
  "$(curl -s -X POST "$BASE/api/v1/repos/$REPO/trash/restore" -H "$H" -d "{\"id\":\"$BIGID\"}" | jq -r '.ok')" "true"
check "restored file is downloadable" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/file?path=/big.bin" -H "$H" | wc -c | tr -d ' ')" "3000000"
RID=$(curl -s "$BASE/api/v1/repos/$REPO/trash" -H "$H" | jq -r '[.entries[] | select(.kind=="dir")][0].id')
check "purge drops the row" \
  "$(curl -s -X DELETE "$BASE/api/v1/repos/$REPO/trash/$RID" -H "$H" | jq -r '.ok')" "true"
check "purged entry is gone from the bin" \
  "$(curl -s "$BASE/api/v1/repos/$REPO/trash" -H "$H" | jq -r '[.entries[] | select(.kind=="dir")] | length')" "0"
curl -s -X DELETE "$BASE/api/v1/repos/$REPO/entry?path=/other.txt" -H "$H" -o /dev/null
check "emptying the bin reports a count" \
  "$(curl -s -X DELETE "$BASE/api/v1/repos/$REPO/trash" -H "$H" | jq -r '.removed >= 1')" "true"

echo "== authz"
check "anonymous read rejected" \
  "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/api/v1/repos/$REPO/dir?path=/")" "401"
check "bad token rejected" \
  "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/api/v1/repos/$REPO/dir?path=/" -H 'Authorization: Bearer deadbeef')" "401"
check "path traversal is a plain 404" \
  "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/api/v1/repos/$REPO/dir?path=../../etc" -H "$H")" "404"

curl -s -X DELETE "$BASE/api/v1/repos/$REPO" -H "$H" -o /dev/null
check "repo deleted" \
  "$(curl -s "$BASE/api/v1/repos" -H "$H" | jq -r --arg id "$REPO" '[.repos[] | select(.id==$id)] | length')" "0"

echo
printf 'passed %d, failed %d\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
