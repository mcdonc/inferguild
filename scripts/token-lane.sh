#!/usr/bin/env bash
# token lane — the serving-token cut (#133), end to end, against a
# scratch guildhall: /v1 answers a serving token, refuses the member
# key and every unkeyed request with the same 401, a revoke kills
# that token alone, and the member key keeps opening the account
# page — the account root's own surfaces. The ledger row's label and
# the dispatched log line are pinned in the Go tests (they need a
# live job); the lane pins the HTTP contract. Binaries are built up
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
echo '{}' > "$tmp/tokens.json"
addr=127.0.0.1:8099
go build -o "$tmp/guildhall" ./guildhall
cleanup() { kill "${gh:-}" 2>/dev/null || true; }
trap cleanup EXIT
fail() { echo "token-lane: FAIL: $*" >&2; exit 1; }

# The stores: the CLI mints into them (the first issue creates each
# file, 0600, hash-only).
"$tmp/guildhall" key issue --member alice --keys "$tmp/keys.json" >"$tmp/key.out" 2>"$tmp/key.log"
key=$(grep -o 'mk_[0-9a-f]*' "$tmp/key.out") || fail "member key mint printed no key"
"$tmp/guildhall" token issue --member alice --label "laptop-openai" --api-tokens "$tmp/api-tokens.json" >"$tmp/tok.out" 2>"$tmp/tok.log"
tok=$(grep -o 'st_[0-9a-f]*' "$tmp/tok.out") || fail "serving token mint printed no token"
"$tmp/guildhall" token issue --member alice --label "phone-agent" --api-tokens "$tmp/api-tokens.json" >"$tmp/tok2.out" 2>"$tmp/tok2.log"
tok2=$(grep -o 'st_[0-9a-f]*' "$tmp/tok2.out") || fail "second mint printed no token"
grep -q "laptop-openai" "$tmp/tok.log" || fail "the mint's output does not name the label"
[ -n "$key" ] && [ -n "$tok" ] && [ "$tok" != "$tok2" ] || fail "mint output unusable"
[ "$(stat -c %a "$tmp/api-tokens.json")" = "600" ] || fail "the tokens file is not 0600"
grep -q "$tok" "$tmp/api-tokens.json" && fail "the tokens file holds the plaintext"

# The authed guildhall: both stores named, the ledger open so the
# boot line carries the whole story.
"$tmp/guildhall" --addr "$addr" --tokens "$tmp/tokens.json" \
  --member-keys "$tmp/keys.json" --api-tokens "$tmp/api-tokens.json" \
  --ledger "$tmp/ledger.db" &>"$tmp/guildhall.log" &
gh=$!
for _ in $(seq 1 100); do grep -q "listening on" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "listening on" "$tmp/guildhall.log" || fail "guildhall never came up"
grep -q "serving tokens: $tmp/api-tokens.json" "$tmp/guildhall.log" \
  || fail "the boot line does not name the serving-tokens store"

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

# 5. Revoke one token: it stops answering at the next request; the
# sibling token and the member key stand.
"$tmp/guildhall" token revoke "$tok" --api-tokens "$tmp/api-tokens.json" >"$tmp/revoke.out" 2>&1 \
  || fail "revoke failed"
grep -q "revoked" "$tmp/revoke.out" || fail "revoke output does not say so"
code=$(code_of -H "Authorization: Bearer $tok" "http://$addr/v1/models")
[ "$code" = "401" ] || fail "a revoked token still answered: $code"
code=$(code_of -H "Authorization: Bearer $tok2" "http://$addr/v1/models")
[ "$code" = "200" ] || fail "the sibling token fell with the revoked one: $code"
code=$(code_of -H "Authorization: Bearer $key" "http://$addr/account/tab")
[ "$code" = "200" ] || fail "the member key lost /account/tab: $code"

echo "SMOKE-OK"
