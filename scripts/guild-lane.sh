#!/usr/bin/env bash
# guild lane — the consumer journey (issue #157), end to end against
# scratch processes: the founder drafts a self-executing invitation,
# `guild join` redeems it and prints the member token exactly once,
# `guild issue` mints an API key with that token, and the
# minted token answers 200 on /v1. Also pinned here: the member token
# never rides argv (the verbs refuse it there), the tab answers, and
# a revoked token stops answering. Run: guild-lane in the devenv
# shell — the Go toolchain is nix-provisioned and exists only there.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "guild-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- guild-lane)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
tmp=$(mktemp -d)
cleanup() { kill "${gh:-}" 2>/dev/null || true; }
trap cleanup EXIT
fail() { echo "guild-lane: FAIL: $*" >&2; exit 1; }

addr=127.0.0.1:8096
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild

# The hall: authed (the member API rides the member tokens), the
# ledger open — every credential lives in it (#232), the founder's
# token mints straight into the table. The founder is named so the
# draft self-executes and mints at once. The api-key table starts
# empty — the mint that fills it is the member's own
# `guild issue`, the path this lane exists to prove.
echo '{}' > "$tmp/node-tokens.json"
"$tmp/guildhall" token issue --member founder --ledger "$tmp/ledger.db" \
  >"$tmp/founder-mtok.out" 2>/dev/null
founder_mtok=$(grep -o 'mt_[0-9a-f]*' "$tmp/founder-mtok.out") \
  || fail "the founder token mint printed no token"

"$tmp/guildhall" --addr "$addr" --node-tokens "$tmp/node-tokens.json" \
  --ledger "$tmp/ledger.db" --founder founder \
  &>"$tmp/guildhall.log" &
gh=$!
for _ in $(seq 1 100); do grep -q "listening on" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "listening on" "$tmp/guildhall.log" || fail "the guildhall never came up: $(cat "$tmp/guildhall.log")"

# The invite: the founder's draft self-executes — the attestation
# comes back minted, code and all.
GUILD_TOKEN="$founder_mtok" "$tmp/guild" invite draft --to cy@example.com \
  --name cy --reason "climbing partner" --hall "http://$addr" \
  >"$tmp/invite.out" 2>"$tmp/invite.log" \
  || fail "the founder's draft refused: $(cat "$tmp/invite.log")"
code=$(grep -o 'inv_[A-Z2-9]\{10\}' "$tmp/invite.out" | head -1) \
  || fail "the minted invitation carried no code"
grep -q '"status": "minted"' "$tmp/invite.out" \
  || fail "the founder's draft did not self-execute: $(cat "$tmp/invite.out")"

# guild join: the code is the capability — no token offered or needed.
# The display name arrives on stdin (the prompt path needs a tty).
name_out=$(printf 'cy\n' | "$tmp/guild" join "$code" --hall "http://$addr") \
  || fail "guild join failed"
grep -q "welcome to the guild, cy" <<<"$name_out" || fail "join did not welcome cy: $name_out"
grep -q "invited by founder" <<<"$name_out" || fail "join did not read the attestation: $name_out"

# The token prints exactly once in the whole run — shown once is the
# contract, and this lane is the run.
tokcount=$(grep -o 'mt_[0-9a-f]*' <<<"$name_out" | sort -u | wc -l)
[ "$tokcount" = "1" ] || fail "join printed $tokcount distinct tokens, want exactly one"
cy_mtok=$(grep -o 'mt_[0-9a-f]*' <<<"$name_out" | head -1)
grep -q "shown once" <<<"$name_out" || fail "join did not say the token shows once"
grep -q "$cy_mtok" "$tmp/ledger.db" && fail "the member token leaked into the ledger"
grep -rq "$cy_mtok" "$tmp/guildhall.log" && fail "the member token reached the hall's log"

# The minted member answers the door: the tab reads the ledger.
tab=$(GUILD_TOKEN="$cy_mtok" "$tmp/guild" tab --hall "http://$addr") \
  || fail "guild tab failed"
grep -q "member:   cy" <<<"$tab" || fail "the tab is not cy's: $tab"

# The board: the member's read of the guild's one board (#285), the
# hall's GET /leaderboard answer printed whole.
board=$(GUILD_TOKEN="$cy_mtok" "$tmp/guild" leaderboard --hall "http://$addr") \
  || fail "guild leaderboard failed"
grep -q "the leaderboard — groats released, rolling 90 days" <<<"$board" \
  || fail "the leaderboard did not print the board: $board"
board_json=$(GUILD_TOKEN="$cy_mtok" "$tmp/guild" leaderboard --json \
  --hall "http://$addr") || fail "guild leaderboard --json failed"
grep -q '"window_days": 90' <<<"$board_json" \
  || fail "the --json board lacks the window: $board_json"

# The API key: minted member-side, printed once.
tok_out=$(GUILD_TOKEN="$cy_mtok" $tmp/guild issue --label myapp \
  --hall "http://$addr") || fail "guild issue failed"
tok=$(grep -o 'sk_[0-9a-f]*' <<<"$tok_out" | head -1) \
  || fail "the token mint printed no token"
grep -q "$tok" "$tmp/ledger.db" && fail "the API key leaked into the ledger"

# The acceptance's last link: the minted token answers 200 on /v1.
code_of() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
vcode=$(code_of -H "Authorization: Bearer $tok" "http://$addr/v1/models")
[ "$vcode" = "200" ] || fail "/v1/models with the minted token: $vcode, want 200"

# The member token stays out of /v1 (the #133 cut, re-checked here
# because the mint now happens member-side).
vcode=$(code_of -H "Authorization: Bearer $cy_mtok" "http://$addr/v1/models")
[ "$vcode" = "401" ] || fail "/v1/models with the member token: $vcode, want 401"

# The token never rides argv: the verb refuses, and the refusal is
# the only thing that happens.
if GUILD_TOKEN= "$tmp/guild" tab --hall "http://$addr" mt_secret </dev/null \
    &>"$tmp/argv.log"; then
  fail "a verb accepted something on argv"
fi
grep -q "never" "$tmp/argv.log" || fail "the argv refusal does not name the rule"

# Revoke kills the token alone.
GUILD_TOKEN="$cy_mtok" $tmp/guild revoke \
  --hall "http://$addr" <<<"$tok" >"$tmp/revoke.out" 2>&1 \
  || fail "guild revoke failed: $(cat "$tmp/revoke.out")"
vcode=$(code_of -H "Authorization: Bearer $tok" "http://$addr/v1/models")
[ "$vcode" = "401" ] || fail "a revoked token still answered: $vcode"
vcode=$(code_of -H "Authorization: Bearer $cy_mtok" "http://$addr/account/tab")
[ "$vcode" = "200" ] || fail "the member token lost the tab: $vcode"

# The address re-point: self-executing, visible in the tab.
GUILD_TOKEN="$cy_mtok" "$tmp/guild" address set cy2@example.com \
  --hall "http://$addr" >"$tmp/addr.out" 2>&1 \
  || fail "guild address set failed: $(cat "$tmp/addr.out")"
grep -q "cy2@example.com" "$tmp/ledger.db" || true  # sqlite is binary; the tab proves it
tab=$(GUILD_TOKEN="$cy_mtok" "$tmp/guild" tab --hall "http://$addr")
grep -q "cy2@example.com" <<<"$tab" || fail "the address change is not in the tab: $tab"

echo "SMOKE-OK"
