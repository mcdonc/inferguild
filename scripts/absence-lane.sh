#!/usr/bin/env bash
# absence lane — the doorbell's live wire (#122), against scratch
# processes and a scratch SMTP relay (dev/smtpsink). Holds are
# seconds: the owner's doorbell at 3s, the founder's at 2s, the
# sweep every 500ms. Two members, two nodes, one cataloged model.
# The proofs: presence (up, paused or active, advertising) mails
# nobody past both holds; a dead dial mails its owner once and the
# founder nothing while another node still serves the model; the
# return resets the spell; both nodes then drop the cataloged slot
# while staying up (a restart against an engine that serves only an
# uncataloged model), and the slot's owner hears the vanished-slot
# line — while the member whose day was already spent meets the
# daily cap, its episode held open in the ledger, and the founder
# hears the promise break exactly once. Run: absence-lane in the
# devenv shell — the Go toolchain is nix-provisioned and exists only
# there.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "absence-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- absence-lane)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
tmp=$(mktemp -d)
cleanup() {
  kill "${gh:-}" "${bda:-}" "${bdb:-}" "${me:-}" "${me2:-}" "${sink:-}" 2>/dev/null || true
}
trap cleanup EXIT
fail() { echo "absence-lane: FAIL: $*" >&2; exit 1; }

addr=127.0.0.1:8123
engaddr=127.0.0.1:8124
eng2addr=127.0.0.1:8126
sinkaddr=127.0.0.1:8125
maillog="$tmp/mail.log"
: > "$maillog"

go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild
go build -o "$tmp/mockengine" ./dev/mockengine
go build -o "$tmp/smtpsink" ./dev/smtpsink

owner_mails() { grep -c 'Subject: testguild: your beadle has gone quiet' "$maillog" || true; }
founder_mails() { grep -c 'Subject: testguild: catalog model unanswerable' "$maillog" || true; }
await_owner() { # <count> — poll until the owner mail count matches
  for _ in $(seq 1 60); do
    [ "$(owner_mails)" = "$1" ] && return 0
    sleep 0.5
  done
  fail "timed out waiting for $1 owner mails: $(cat "$maillog")"
}
await_founder() { # <count> — poll until the founder mail count matches
  for _ in $(seq 1 60); do
    [ "$(founder_mails)" = "$1" ] && return 0
    sleep 0.5
  done
  fail "timed out waiting for $1 founder mails: $(cat "$maillog")"
}

# The scratch relay: every mail the hall sends lands in maillog.
"$tmp/smtpsink" --addr "$sinkaddr" --out "$maillog" &>"$tmp/sink.log" &
sink=$!
for _ in $(seq 1 100); do grep -q "listening" "$tmp/sink.log" && break; sleep 0.1; done
grep -q "listening" "$tmp/sink.log" || fail "the sink never came up: $(cat "$tmp/sink.log")"

# The hall: holds in seconds, the relay wired, the founder's own
# inbox on — the boot block must name the doorbell.
"$tmp/guildhall" catalog keygen -o "$tmp/key.pem" > "$tmp/pub.pem" 2>/dev/null
cp dev/catalog.json "$tmp/catalog.json"
echo '{}' > "$tmp/node-tokens.json"
echo '{}' > "$tmp/member-tokens.json"
echo '{}' > "$tmp/api-keys.json"
fk_out=$($tmp/guildhall token issue --member founder --ledger "$tmp/ledger.db" 2>/dev/null) \
  || fail "the founder token mint refused: $fk_out"
founder_mtok=$(grep -o 'mt_[0-9a-f]*' <<<"$fk_out" | head -1) \
  || fail "the founder token mint printed no token"
"$tmp/guildhall" --addr "$addr" --auth --node-tokens "$tmp/node-tokens.json" \
  --member-tokens "$tmp/member-tokens.json" --api-keys "$tmp/api-keys.json" \
  --ledger "$tmp/ledger.db" --founder founder --guild-name testguild \
  --catalog "$tmp/catalog.json" --catalog-key "$tmp/key.pem" \
  --notify-email founder@hall.test --smtp-addr "$sinkaddr" \
  --smtp-from hall@hall.test \
  --absence-owner-after 3s --absence-model-after 2s --absence-sweep 500ms \
  &>"$tmp/guildhall.log" &
gh=$!
for _ in $(seq 1 100); do grep -q "listening on" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "listening on" "$tmp/guildhall.log" \
  || fail "the guildhall never came up: $(cat "$tmp/guildhall.log")"
grep -q "absence doorbell: owner mail after 3s, founder model mail after 2s" \
  "$tmp/guildhall.log" \
  || fail "the boot block does not name the doorbell: $(grep listening "$tmp/guildhall.log")"

# Two members, two nodes, one model: cy and pat each take an
# invite (the address rides it — the doorbell's recipient), join
# through the signup page, and link a daemon. The invitation mail
# lands in the sink and stays there; the doorbell subjects are what
# the counts read.
GUILD_TOKEN="$founder_mtok" "$tmp/guild" invite draft --to cy@example.com \
  --name cy --reason "climbing partner" --hall "http://$addr" \
  >"$tmp/invite-a.out" 2>"$tmp/invite-a.log" \
  || fail "cy's draft refused: $(cat "$tmp/invite-a.log")"
codea=$(grep -o 'inv_[A-Z2-9]\{10\}' "$tmp/invite-a.out" | head -1) \
  || fail "cy's invitation carried no code"
GUILD_TOKEN="$founder_mtok" "$tmp/guild" invite draft --to pat@example.com \
  --name pat --reason "climbing partner" --hall "http://$addr" \
  >"$tmp/invite-b.out" 2>"$tmp/invite-b.log" \
  || fail "pat's draft refused: $(cat "$tmp/invite-b.log")"
codeb=$(grep -o 'inv_[A-Z2-9]\{10\}' "$tmp/invite-b.out" | head -1) \
  || fail "pat's invitation carried no code"
cy_mtok=$(curl -s -H 'Accept: text/html' -X POST "http://$addr/signup/$codea" \
  --data 'name=cy&agree=yes' | grep -o 'mt_[0-9a-f]*' | head -1) \
  || fail "cy's signup minted no token"
pat_mtok=$(curl -s -H 'Accept: text/html' -X POST "http://$addr/signup/$codeb" \
  --data 'name=pat&agree=yes' | grep -o 'mt_[0-9a-f]*' | head -1) \
  || fail "pat's signup minted no token"

# One engine, two daemons: both nodes advertise the cataloged model.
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
"$tmp/mockengine" --addr "$engaddr" --model mock-8b-q4 --parallel 2 &>"$tmp/mockengine.log" &
me=$!
start_daemon() { # <state-dir> <log>
  "$tmp/guild" serve --guildhall "ws://$addr/node" --state "$1" &>"$2" &
}
# Each member attaches their own machine (#242): the state dir is
# the daemon's whole configuration (#252), so it is seeded
# fixtures-first — engine.json and the pin stand through attach's
# pin-once guard, and the mint writes node.json.
for pair in "a:$cy_mtok" "b:$pat_mtok"; do
  who=${pair%%:*}; mtok=${pair##*:}
  mkdir -p "$tmp/gs-$who"
  cp "$tmp/engine.json" "$tmp/gs-$who/engine.json"
  cp "$tmp/pub.pem" "$tmp/gs-$who/catalog.pub"
  GUILD_TOKEN="$mtok" "$tmp/guild" attach \
    --engine-url "http://$engaddr" \
    --model mock-8b-q4 --container gguf --path dev/weights \
    --quant q4_0 --context 8192 \
    --state "$tmp/gs-$who" \
    --hall "http://$addr" &>"$tmp/attach-$who.log" \
    || fail "$who's attach refused: $(cat "$tmp/attach-$who.log")"
done
start_daemon "$tmp/gs-a" "$tmp/guild-a.log"; bda=$!
start_daemon "$tmp/gs-b" "$tmp/guild-b.log"; bdb=$!
for pair in "a:$cy_mtok" "b:$pat_mtok"; do
  who=${pair%%:*}; mtok=${pair##*:}
  ok=""
  for _ in $(seq 1 200); do
    grep -q "guildhall connected" "$tmp/guild-$who.log" && ok=1 && break
    sleep 0.1
  done
  [ -n "$ok" ] || fail "$who's daemon never connected: $(cat "$tmp/guild-$who.log")"
done

# Proof 1 — presence mails nobody: well past both holds, active and
# then paused (a pause keeps the model list — the sweep reads it as
# presence, which is state 1's whole point), no doorbell rings. The
# invite mails in the sink are the relay's liveness proof.
grep -q 'Subject: your invitation to testguild' "$maillog" \
  || fail "the invite mail never reached the relay: $(cat "$maillog")"
"$tmp/guild" pause --state "$tmp/gs-a" &>"$tmp/pause.log" \
  || fail "guild pause failed: $(cat "$tmp/pause.log")"
sleep 4
[ "$(owner_mails)" = "0" ] && [ "$(founder_mails)" = "0" ] \
  || fail "presence or pause mailed: $(cat "$maillog")"
"$tmp/guild" resume --state "$tmp/gs-a" &>"$tmp/resume.log" \
  || fail "guild resume failed: $(cat "$tmp/resume.log")"

# Proof 2 — the dead dial: cy's daemon dies. cy hears once at the
# hold (the offline line); the founder hears nothing, because pat's
# node still serves the model — zero servers means zero servers.
kill "$bda" 2>/dev/null; bda=""
await_owner 1
# The founder stays silent: pat's node still serves the model. The
# sleep gives the founder's own hold its window before the silence
# is asserted — delay only strengthens a silence check.
sleep 2
[ "$(founder_mails)" = "0" ] \
  || fail "a served model rang the founder: $(cat "$maillog")"
[ "$(owner_mails)" = "1" ] \
  || fail "the dead dial mailed the owner $(owner_mails) times"
grep -q "hasn't offered capacity" "$maillog" \
  || fail "the owner mail lost the offline line: $(cat "$maillog")"
grep -q "To: cy@example.com" "$maillog" \
  || fail "the owner mail did not reach cy: $(cat "$maillog")"
# The spell had its mail: another sweep adds nothing.
sleep 1
[ "$(owner_mails)" = "1" ] || fail "a mailed spell rang twice"

# Proof 3 — the return resets: cy's daemon comes back, the model is
# advertised again, and a quiet spell that ended mails nobody late.
start_daemon "$tmp/gs-a" "$tmp/guild-a2.log"; bda=$!
ok=""
for _ in $(seq 1 200); do
  grep -q "guildhall connected" "$tmp/guild-a2.log" && ok=1 && break
  sleep 0.1
done
[ -n "$ok" ] || fail "cy's daemon never reconnected: $(cat "$tmp/guild-a2.log")"
sleep 1
[ "$(owner_mails)" = "1" ] && [ "$(founder_mails)" = "0" ] \
  || fail "the return mailed anyway: $(cat "$maillog")"

# Proof 4 — the slot vanishes while the nodes stay up: both daemons
# restart against a second engine serving an uncataloged model.
# Same linked nodes, same sessions, new advertisements — the
# cataloged slot vanished from nodes that are still present. (The
# drafts they send for the uncataloged model ring the founder's
# blessing doorbell into the sink; the counts grep only the absence
# subjects.) pat's cap is clean, so the vanished-slot line reaches
# pat; cy's day was spent in proof 2, so the cap holds cy's episode
# open in the ledger — the anti-nag contract working in the wild.
"$tmp/mockengine" --addr "$eng2addr" --model other-13b --parallel 1 \
  &>"$tmp/mockengine2.log" &
me2=$!
cat > "$tmp/engine2.json" <<ENGINE2
{
  "identity": "mock-engine b0",
  "url": "http://$eng2addr",
  "parallel": 1,
  "models": [
    {"id": "other-13b", "container": "gguf", "path": "dev/weights",
     "quant": "q4_0", "context": 8192}
  ]
}
ENGINE2
kill "$bda" "$bdb" 2>/dev/null; bda=""; bdb=""
# The state dir is the whole configuration: the second engine's
# config replaces each state dir's engine.json before the restart.
for who in a b; do cp "$tmp/engine2.json" "$tmp/gs-$who/engine.json"; done
start_daemon "$tmp/gs-a" "$tmp/guild-a3.log"; bda=$!
start_daemon "$tmp/gs-b" "$tmp/guild-b3.log"; bdb=$!
for who in a b; do
  ok=""
  for _ in $(seq 1 200); do
    grep -q "guildhall connected" "$tmp/guild-$who"3.log && ok=1 && break
    sleep 0.1
  done
  [ -n "$ok" ] || fail "$who's daemon never came back: $(cat "$tmp/guild-$who"3.log)"
done
await_owner 2
await_founder 1

grep -q "no longer advertised" "$maillog" \
  || fail "the second mail lost the vanished-slot line: $(cat "$maillog")"
grep -q "To: pat@example.com" "$maillog" \
  || fail "the vanished-slot mail did not reach pat: $(cat "$maillog")"
offline_lines=$(grep -c "hasn't offered capacity" "$maillog")
[ "$offline_lines" = "1" ] \
  || fail "a connected node read as offline: $(cat "$maillog")"
[ "$(founder_mails)" = "1" ] \
  || fail "the founder heard $(founder_mails) times at the zero-servers hold"
grep -q "the last serving node was" "$maillog" \
  || fail "the founder mail lost the last serving node: $(cat "$maillog")"
sleep 1
[ "$(owner_mails)" = "2" ] && [ "$(founder_mails)" = "1" ] \
  || fail "a spell rang twice: $(cat "$maillog")"

# The cap's ledger proof: cy's node episode is open and unmailed —
# detected, held by the daily cap, ready for tomorrow's mail.
held=$(python3 - "$tmp/ledger.db" <<'PY'
import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
rows = list(db.execute(
    "SELECT mailed_at FROM absence_episodes WHERE kind = 'node'"))
print(sum(1 for (m,) in rows if m == ""))
PY
)
[ "$held" = "1" ] || fail "the cap-held episode is not in the ledger: $held"

echo "absence-lane: PASS — presence silent, dead dial rings its owner once, the return resets, the vanished slot rings its own line, the cap holds what it must" >&2
