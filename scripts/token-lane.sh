#!/usr/bin/env bash
# token lane — the serving-token cut (#133), end to end, against a
# scratch guildhall: the member mints through the member surface
# (#154), /v1 answers a serving token, refuses the member key and
# every unkeyed request with the same 401, and the founder's
# by-name revoke (#186) kills one app's tokens alone while the
# member key keeps opening the tab. The ledger row's label and the
# dispatched log line are pinned in the Go tests (they need a live
# job); the lane pins the HTTP contract. Binaries are built up
# front and run directly (not `go run` in the background: a go-run
# wrapper holds the lane's output pipe and its kill does not reach
# the child binary). Run: token-lane in the devenv shell — the Go
# toolchain is nix-provisioned and exists only there.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "token-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- token-lane)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
tmp=$(mktemp -d)
# Both stores must exist at boot, mode 0600 — bearer-secret files,
# seeded empty the way the module seeds them.
echo '{}' > "$tmp/tokens.json" && chmod 600 "$tmp/tokens.json"
echo '{}' > "$tmp/api-tokens.json" && chmod 600 "$tmp/api-tokens.json"
addr=127.0.0.1:8099
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild
cleanup() { kill "${gh:-}" 2>/dev/null || true; }
trap cleanup EXIT
fail() { echo "token-lane: FAIL: $*" >&2; exit 1; }

# The member key: the founder mints it unilaterally (the first key
# creates the keys file, 0600, hash-only).
"$tmp/guildhall" key issue --member alice --keys "$tmp/keys.json" >"$tmp/key.out" 2>"$tmp/key.log"
key=$(grep -o 'mk_[0-9a-f]*' "$tmp/key.out") || fail "member key mint printed no key"
[ -n "$key" ] || fail "member key output unusable"

# The authed guildhall: both stores named (both must exist at
# boot), the ledger open so the boot line carries the whole story.
"$tmp/guildhall" --addr "$addr" --tokens "$tmp/tokens.json" \
  --member-keys "$tmp/keys.json" --api-tokens "$tmp/api-tokens.json" \
  --ledger "$tmp/ledger.db" --founder alice &>"$tmp/guildhall.log" &
gh=$!
for _ in $(seq 1 100); do grep -q "listening on" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "listening on" "$tmp/guildhall.log" || fail "guildhall never came up"
grep -q "serving tokens: $tmp/api-tokens.json" "$tmp/guildhall.log" \
  || fail "the boot line does not name the serving-tokens store"

# The mints: the member surface's act (#154) — the member key
# against POST /tokens, one label per app. The plaintext rides the
# reply alone; the file keeps its hash.
mint() {
  curl -s -X POST -H "Authorization: Bearer $key" -H 'content-type: application/json' \
    -d "{\"label\":\"$1\"}" "http://$addr/tokens"
}
reply=$(mint laptop-openai) || fail "first mint request failed"
echo "$reply" | grep -q laptop-openai || fail "the mint reply does not name the label"
tok=$(echo "$reply" | grep -o 'st_[0-9a-f]*') || fail "first mint printed no token"
reply2=$(mint phone-agent) || fail "second mint request failed"
tok2=$(echo "$reply2" | grep -o 'st_[0-9a-f]*') || fail "second mint printed no token"
[ -n "$tok" ] && [ "$tok" != "$tok2" ] || fail "mint output unusable"
[ "$(stat -c %a "$tmp/api-tokens.json")" = "600" ] || fail "the tokens file is not 0600"
grep -q "$tok" "$tmp/api-tokens.json" && fail "the tokens file holds the plaintext"

code_of() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

# 1. /v1 answers the serving token — the Book of Rates is behind the
# same gate, and an empty catalog is an honest empty list.
code=$(code_of -H "Authorization: Bearer $tok" "http://$addr/v1/models")
[ "$code" = "200" ] || fail "/v1/models with a serving token: $code, want 200"
curl -s -H "Authorization: Bearer $tok" "http://$addr/v1/models" | grep -q '"object":"list"' \
  || fail "/v1/models did not answer the OpenAI list shape"

# 2. /v1 refuses the member key — both routes, the fixed 401. The
# key still exists; it just has no /v1 job anymore (#133).
code=$(code_of -H "Authorization: Bearer $key" "http://$addr/v1/models")
[ "$code" = "401" ] || fail "/v1/models with the member key: $code, want 401"
code=$(code_of -X POST -H "Authorization: Bearer $key" -H 'content-type: application/json' \
  -d '{"model":"x","messages":[{"role":"user","content":"hi"}]}' "http://$addr/v1/chat/completions")
[ "$code" = "401" ] || fail "/v1/chat/completions with the member key: $code, want 401"
curl -s -X POST -H "Authorization: Bearer $key" -H 'content-type: application/json' \
  -d '{"model":"x","messages":[{"role":"user","content":"hi"}]}' \
  "http://$addr/v1/chat/completions" | grep -q 'invalid or missing API token' \
  || fail "the member-key refusal is not the fixed 401 body"

# 3. Unkeyed requests refuse with the same answer.
code=$(code_of "http://$addr/v1/models")
[ "$code" = "401" ] || fail "/v1/models unkeyed: $code, want 401"
code=$(code_of -X POST "http://$addr/v1/chat/completions")
[ "$code" = "401" ] || fail "/v1/chat/completions unkeyed: $code, want 401"

# 4. The tab answers the member key — the account root's own
# surface, untouched by the cut (#158: the page is gone, the tab
# is the read).
code=$(code_of -H "Authorization: Bearer $key" "http://$addr/account/tab")
[ "$code" = "200" ] || fail "/account/tab with the member key: $code, want 200"

# 5. The founder's by-name revoke (#186, over the member key since
# #191): no plaintext changes hands — member and label name the app —
# and it kills every token under the pair. It stops answering at the
# next request; the sibling app's token and the member key stand.
GUILD_KEY="$key" "$tmp/guild" token revoke alice laptop-openai \
  --hall "http://$addr" >"$tmp/revoke.out" 2>&1 \
  || fail "revoke failed"
grep -q "revoked 1 serving token" "$tmp/revoke.out" || fail "revoke output does not say so"
code=$(code_of -H "Authorization: Bearer $tok" "http://$addr/v1/models")
[ "$code" = "401" ] || fail "a revoked token still answered: $code"
code=$(code_of -H "Authorization: Bearer $tok2" "http://$addr/v1/models")
[ "$code" = "200" ] || fail "the sibling token fell with the revoked one: $code"
code=$(code_of -H "Authorization: Bearer $key" "http://$addr/account/tab")
[ "$code" = "200" ] || fail "the member key lost /account/tab: $code"

echo "SMOKE-OK"
