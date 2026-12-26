#!/usr/bin/env bash
# signup lane — the no-chat journey (#120), end to end against
# scratch processes: the founder drafts a self-executing invitation,
# the invitee's browser opens the signup page (GET /signup/<code>
# renders the attestation, the house rules, and the form), the form
# POST mints the member token — shown exactly once — and the page's
# pointers carry the member journey from there: the minted token
# opens the member API's tab, `guild issue` mints an API key, and
# the key answers 200 on /v1. The lane drives the machine half
# itself: `guild attach` mints the machine's node identity with the
# same token, and the daemon connects on its first hello. No
# founder message after the draft; the only founder act is the
# draft itself. Run:
# signup-lane in the devenv shell — the Go toolchain is
# nix-provisioned and exists only there.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "signup-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- signup-lane)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
tmp=$(mktemp -d)
cleanup() { kill "${gh:-}" "${bd:-}" "${me:-}" 2>/dev/null || true; }
trap cleanup EXIT
fail() { echo "signup-lane: FAIL: $*" >&2; exit 1; }

addr=127.0.0.1:8098
engaddr=127.0.0.1:8095
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild
go build -o "$tmp/mockengine" ./dev/mockengine

# The hall: authed, ledger open, the founder named so the draft
# self-executes and mints at once. The api-keys store starts
# empty — the mint that fills it is the member's own.
echo '{}' > "$tmp/node-tokens.json"
echo '{}' > "$tmp/api-keys.json"
echo '{}' > "$tmp/member-tokens.json" && chmod 600 "$tmp/member-tokens.json"
"$tmp/guildhall" token issue --member founder --ledger "$tmp/ledger.db" \
  >"$tmp/founder-mtok.out" 2>/dev/null
founder_mtok=$(grep -o 'mt_[0-9a-f]*' "$tmp/founder-mtok.out") \
  || fail "the founder token mint printed no token"

# The catalog the daemon pins (the lane's node loads a fixture
# model only after the signature and the shard hash pass).
go run ./guildhall catalog keygen -o "$tmp/key.pem" > "$tmp/pub.pem" 2>/dev/null
cp dev/catalog.json "$tmp/catalog.json"

# The scratch engine the beadle points at (#110: attach-only).
cat > "$tmp/engine.json" <<ENGINE
{
  "identity": "mock-engine b0",
  "url": "http://$engaddr",
  "parallel": 2,
  "models": [
    {"id": "mock-8b-q4", "container": "gguf", "path": "dev/weights",
     "quant": "q4_0", "context": 8192}
  ]
}
ENGINE
"$tmp/mockengine" --addr "$engaddr" --model mock-8b-q4 --parallel 2 &> "$tmp/mockengine.log" &
me=$!

"$tmp/guildhall" --addr "$addr" --node-tokens "$tmp/node-tokens.json" \
  --member-tokens "$tmp/member-tokens.json" --api-keys "$tmp/api-keys.json" \
  --ledger "$tmp/ledger.db" --founder founder \
  --catalog "$tmp/catalog.json" --catalog-key "$tmp/key.pem" \
  &>"$tmp/guildhall.log" &
gh=$!
up=""
for _ in $(seq 1 100); do
  grep -q "listening on" "$tmp/guildhall.log" && up=1 && break
  sleep 0.1
done
[ -n "$up" ] || fail "the guildhall never came up: $(cat "$tmp/guildhall.log")"
grep -q "signup at GET and POST /signup/<code>" "$tmp/guildhall.log" \
  || fail "the boot block does not name the signup page: $(grep 'listening' "$tmp/guildhall.log")"

# The invite: the founder's one act. The draft self-executes.
GUILD_TOKEN="$founder_mtok" "$tmp/guild" invite draft --to cy@example.com \
  --name cy --reason "climbing partner" --hall "http://$addr" \
  >"$tmp/invite.out" 2>"$tmp/invite.log" \
  || fail "the founder's draft refused: $(cat "$tmp/invite.log")"
code=$(grep -o 'inv_[A-Z2-9]\{10\}' "$tmp/invite.out" | head -1) \
  || fail "the minted invitation carried no code"
grep -q '"signup_url": "http://127.0.0.1:8098/signup/'"$code"'"' \
  "$tmp/invite.out" \
  || fail "the attestation does not carry the signup page's URL: $(cat "$tmp/invite.out")"

# Step 2, in a browser: the page renders the attestation and the
# rules, the mailbox read-only, the name prefilled.
page=$(curl -s -H 'Accept: text/html' "http://$addr/signup/$code")
grep -q "invited by <strong>founder</strong>" <<<"$page" \
  || fail "the signup page lost the attestation: $page"
grep -q "the house rules" <<<"$page" || fail "the signup page lost the rules"
grep -q 'value="cy@example.com" readonly' <<<"$page" \
  || fail "the invite-carried address is not on the page, read-only"
grep -q 'name="name" value="cy"' <<<"$page" \
  || fail "the display name is not prefilled with the attested invitee"

# The refusal half: a dead code answers the honest refusal and
# mints nothing.
dead=$(curl -s -o /dev/null -w '%{http_code}' -H 'Accept: text/html' \
  "http://$addr/signup/inv_DEADCODE99")
[ "$dead" = "404" ] || fail "a dead code answered $dead, want the honest 404"

# Step 2, submitted: agree to the rules, one POST, the token — shown
# once. The posted email is a lie on purpose: the readonly box shows
# the attested address, and the hall must bind exactly that — the
# form's email field is decoration, and the mint proves it by
# succeeding anyway. Exactly one mt_ may appear in the whole
# journey's HTTP bodies.
joined=$(curl -s -H 'Accept: text/html' -X POST "http://$addr/signup/$code" \
  --data 'name=cy&agree=yes&email=attacker@example.com')
cy_mtok=$(grep -o 'mt_[0-9a-f]*' <<<"$joined" | head -1) \
  || fail "the joined page carries no member token: $joined"
tokens_in_page=$(grep -o 'mt_[0-9a-f]*' <<<"$joined" | sort -u | wc -l)
[ "$tokens_in_page" = "1" ] || fail "the joined page printed $tokens_in_page tokens, want exactly one"
grep -q "shown once, and never again" <<<"$joined" \
  || fail "the joined page does not say the token shows once: $joined"
# #342: the page's next-step pointer is the member half of the
# journey (the API key the lane mints next); attaching a machine is
# an optional share, not the join's continuation.
grep -q "guild issue" <<<"$joined" \
  || fail "the joined page lost the next-step pointer"

# The token never rides the hall's log or its stores in plaintext.
grep -q "$cy_mtok" "$tmp/ledger.db" && fail "the member token leaked into a store"
grep -rq "$cy_mtok" "$tmp/guildhall.log" && fail "the member token reached the hall's log"

# One credential space: the minted token opens the member API's tab
# (#158 — the hall keeps no member HTML; the CLI is the only member
# act).
acct=$(curl -s -H "Authorization: Bearer $cy_mtok" "http://$addr/account/tab")
grep -q "cy" <<<"$acct" || fail "the minted token does not open the tab"

# The address re-point (#128): the member's own act, recorded in
# the ledger. The tab carries the new word; the attestation row
# keeps the attested one.
GUILD_TOKEN="$cy_mtok" "$tmp/guild" address set cy2@example.com \
  --hall "http://$addr" || fail "guild address set failed"
acct=$(curl -s -H "Authorization: Bearer $cy_mtok" "http://$addr/account/tab")
grep -q "cy2@example.com" <<<"$acct" \
  || fail "the tab does not carry the re-pointed address: $acct"
tab=$(GUILD_TOKEN="$cy_mtok" "$tmp/guild" tab --hall "http://$addr") \
  || fail "guild tab failed"
grep -q "cy2@example.com" <<<"$tab" \
  || fail "the tab does not carry the re-pointed address: $tab"

# The minted token proves provenance in the ledger: one accepted
# account, sponsor founder, fingerprint on the row.
"$tmp/guildhall" member list --ledger "$tmp/ledger.db" > "$tmp/members.out"
grep -q "cy	invited by founder (the founder's own invitation)" "$tmp/members.out" \
  || fail "member list lacks cy's provenance: $(cat "$tmp/members.out")"
grep -q "founder	no attested invitation" "$tmp/members.out" \
  || fail "member list lacks the founder's honest line"

# A second submission is the honest refusal — a code grants once.
second=$(curl -s -o /dev/null -w '%{http_code}' -H 'Accept: text/html' \
  -X POST "http://$addr/signup/$code" --data 'name=cy&agree=yes')
[ "$second" = "404" ] || fail "a second signup answered $second, want the honest 404"

# Steps 4–5: `guild attach` mints the machine's node identity with
# the same minted token — no founder in the loop, no code, no
# waiting phase (#242) — and the daemon connects on its first
# hello. The state dir is the daemon's whole configuration (#252):
# seeded fixtures-first, attach merges into the config and keeps
# the standing pin, and serve runs bare.
mkdir -p "$tmp/guild-state"
cp "$tmp/engine.json" "$tmp/guild-state/engine.json"
cp "$tmp/pub.pem" "$tmp/guild-state/catalog.pub"
GUILD_TOKEN="$cy_mtok" "$tmp/guild" attach \
  --engine-url "http://$engaddr" \
  --model mock-8b-q4 --container gguf --path dev/weights \
  --quant q4_0 --context 8192 \
  --state "$tmp/guild-state" \
  --hall "http://$addr" 2>"$tmp/attach.log" \
  || fail "guild attach refused: $(cat "$tmp/attach.log")"
"$tmp/guild" serve --guildhall "ws://$addr/node" --state "$tmp/guild-state" \
  &> "$tmp/guild.log" &
bd=$!
ok=""
for _ in $(seq 1 200); do
  grep -q "guildhall connected" "$tmp/guild.log" && ok=1 && break
  sleep 0.1
done
[ -n "$ok" ] || fail "the daemon never authenticated with the minted identity: $(cat "$tmp/guild.log")"

# The journey's last leg: an app's API key, minted
# member-side, answers /v1.
tok_out=$(GUILD_TOKEN="$cy_mtok" $tmp/guild issue --label myapp \
  --hall "http://$addr") || fail "guild issue failed"
tok=$(grep -o 'sk_[0-9a-f]*' <<<"$tok_out" | head -1) \
  || fail "the API key mint printed no token"
# Connected is not serving: the node advertises after its first
# probe and benchmark pass, so the first /v1 calls 404 until the
# routing table carries the model. Wait bounded, then judge.
ans=""
for _ in $(seq 1 200); do
  ans=$(curl -s -o /dev/null -w '%{http_code}' \
    http://"$addr"/v1/chat/completions \
    -H "Authorization: Bearer $tok" \
    -H 'content-type: application/json' \
    -d '{"model":"mock-8b-q4","messages":[{"role":"user","content":"hello guild"}]}')
  [ "$ans" = "200" ] && break
  sleep 0.1
done
[ "$ans" = "200" ] || fail "the minted token does not answer /v1: $ans"

echo "signup-lane: PASS — invite → page → token once → account → self-approval → serving, no founder message after the draft" >&2
