#!/usr/bin/env bash
# token lane — the API-key cut (#133), end to end, against a
# scratch guildhall: the member mints through the member surface
# (#154), /v1 answers an API key, refuses the member token and
# every unkeyed request with the same 401, and the founder's
# by-name revoke (#186) kills one app's keys alone while the
# member token keeps opening the tab. The ledger row's label and the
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
echo '{}' > "$tmp/node-tokens.json" && chmod 600 "$tmp/node-tokens.json"
echo '{}' > "$tmp/api-keys.json" && chmod 600 "$tmp/api-keys.json"
echo '{}' > "$tmp/member-tokens.json" && chmod 600 "$tmp/member-tokens.json"
addr=127.0.0.1:8099
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild
cleanup() { kill "${gh:-}" 2>/dev/null || true; }
trap cleanup EXIT
fail() { echo "token-lane: FAIL: $*" >&2; exit 1; }

# The member token: the founder mints it unilaterally (the first
# token creates the member-tokens file, 0600, hash-only).
"$tmp/guildhall" token issue --member alice --ledger "$tmp/ledger.db" >"$tmp/mtok.out" 2>"$tmp/mtok.log"
mtok=$(grep -o 'mt_[0-9a-f]*' "$tmp/mtok.out") || fail "member token mint printed no token"
[ -n "$mtok" ] || fail "member token output unusable"

# The authed guildhall: both stores named (both must exist at
# boot), the ledger open so the boot block carries the whole story.
"$tmp/guildhall" --addr "$addr" --node-tokens "$tmp/node-tokens.json" \
  --member-tokens "$tmp/member-tokens.json" --api-keys "$tmp/api-keys.json" \
  --ledger "$tmp/ledger.db" --founder alice &>"$tmp/guildhall.log" &
gh=$!
for _ in $(seq 1 100); do grep -q "listening on" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "listening on" "$tmp/guildhall.log" || fail "guildhall never came up"
grep -q "credential stores: ledger $tmp/ledger.db" "$tmp/guildhall.log" \
  || fail "the boot block does not name the ledger as the credential store"

# The mints: the member surface's act (#154) — the member token
# against POST /tokens, one label per app. The plaintext rides the
# reply alone; the file keeps its hash.
mint() {
  curl -s -X POST -H "Authorization: Bearer $mtok" -H 'content-type: application/json' \
    -d "{\"label\":\"$1\"}" "http://$addr/tokens"
}
reply=$(mint laptop-openai) || fail "first mint request failed"
echo "$reply" | grep -q laptop-openai || fail "the mint reply does not name the label"
ak=$(echo "$reply" | grep -o 'sk_[0-9a-f]*') || fail "first mint printed no API key"
reply2=$(mint phone-agent) || fail "second mint request failed"
ak2=$(echo "$reply2" | grep -o 'sk_[0-9a-f]*') || fail "second mint printed no API key"
[ -n "$ak" ] && [ "$ak" != "$ak2" ] || fail "mint output unusable"
grep -q "$ak" "$tmp/ledger.db" && fail "the ledger holds the plaintext"

code_of() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

# 1. /v1 answers the API key — the Book of Rates is behind the
# same gate, and an empty catalog is an honest empty list.
code=$(code_of -H "Authorization: Bearer $ak" "http://$addr/v1/models")
[ "$code" = "200" ] || fail "/v1/models with an API key: $code, want 200"
curl -s -H "Authorization: Bearer $ak" "http://$addr/v1/models" | grep -q '"object":"list"' \
  || fail "/v1/models did not answer the OpenAI list shape"

# 2. /v1 refuses the member token — both routes, the fixed 401. The
# token still exists; it just has no /v1 job anymore (#133).
code=$(code_of -H "Authorization: Bearer $mtok" "http://$addr/v1/models")
[ "$code" = "401" ] || fail "/v1/models with the member token: $code, want 401"
code=$(code_of -X POST -H "Authorization: Bearer $mtok" -H 'content-type: application/json' \
  -d '{"model":"x","messages":[{"role":"user","content":"hi"}]}' "http://$addr/v1/chat/completions")
[ "$code" = "401" ] || fail "/v1/chat/completions with the member token: $code, want 401"
curl -s -X POST -H "Authorization: Bearer $mtok" -H 'content-type: application/json' \
  -d '{"model":"x","messages":[{"role":"user","content":"hi"}]}' \
  "http://$addr/v1/chat/completions" | grep -q 'invalid or missing API key' \
  || fail "the member-token refusal is not the fixed 401 body"

# 3. Unkeyed requests refuse with the same answer.
code=$(code_of "http://$addr/v1/models")
[ "$code" = "401" ] || fail "/v1/models unkeyed: $code, want 401"
code=$(code_of -X POST "http://$addr/v1/chat/completions")
[ "$code" = "401" ] || fail "/v1/chat/completions unkeyed: $code, want 401"

# 4. The tab answers the member token — the account root's own
# surface, untouched by the cut (#158: the page is gone, the tab
# is the read).
code=$(code_of -H "Authorization: Bearer $mtok" "http://$addr/account/tab")
[ "$code" = "200" ] || fail "/account/tab with the member token: $code, want 200"

# 5. The founder's by-name revoke (#186, over the member token since
# #191): no plaintext changes hands — member and label name the app —
# and it kills every key under the pair. It stops answering at the
# next request; the sibling app's key and the member token stand.
GUILD_TOKEN="$mtok" "$tmp/guild" revoke alice laptop-openai \
  --hall "http://$addr" >"$tmp/revoke.out" 2>&1 \
  || fail "revoke failed"
grep -q "revoked 1 API key(s)" "$tmp/revoke.out" || fail "revoke output does not say so"
code=$(code_of -H "Authorization: Bearer $ak" "http://$addr/v1/models")
[ "$code" = "401" ] || fail "a revoked key still answered: $code"
code=$(code_of -H "Authorization: Bearer $ak2" "http://$addr/v1/models")
[ "$code" = "200" ] || fail "the sibling key fell with the revoked one: $code"
code=$(code_of -H "Authorization: Bearer $mtok" "http://$addr/account/tab")
[ "$code" = "200" ] || fail "the member token lost /account/tab: $code"

echo "SMOKE-OK"
