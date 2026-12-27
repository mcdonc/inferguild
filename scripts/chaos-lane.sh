#!/usr/bin/env bash
# chaos lane (issue #371): kill processes at random points under a
# live, loaded stack and prove the ledger lands consistent. The
# stack is signup-lane's shape — authed guildhall, smtpsink as the
# mail relay, mockengine behind a real daemon, a member who joined
# through an invite and serves his own traffic — with two live
# writers running: a chat loop through the relay (metering rows,
# spend entries) and an invite loop through the mail path
# (invitation rows, greylist retries).
#
# Each round picks a victim — guildhall, daemon, engine, or mail
# sink — and kills it with SIGKILL at a random moment mid-traffic,
# restarts it, and waits for the stack to converge again (a chat
# served end to end). What the lane pins: the stack recovers on
# its own (reconnect backoff, health probe, mail retry), and
# dev/ledgercheck — the replay referee — opens the store the kills
# left behind and holds every invariant: balances equal the journal
# fold, the box never went negative, money is conserved, and every
# spend entry has its metering row.
#
# Reproducibility: the victim and delay draws come from bash's
# seeded RANDOM. The default seed is time-derived and printed; pass
# SEED=<n> ROUNDS=<n> to replay a run exactly.
#
# Requires the devenv shell: the Go toolchain is nix-provisioned.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "chaos-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- chaos-lane)" >&2
  exit 127
fi
tmp=$(mktemp -d)
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

SEED="${SEED:-$(( $(date +%s) % 32768 ))}"
ROUNDS="${ROUNDS:-6}"
RANDOM="$SEED"
echo "chaos-lane: seed=$SEED rounds=$ROUNDS"

addr=127.0.0.1:8110
engaddr=127.0.0.1:8111
sinkaddr=127.0.0.1:8112

go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild
go build -o "$tmp/mockengine" ./dev/mockengine
go build -o "$tmp/smtpsink" ./dev/smtpsink
go build -o "$tmp/ledgercheck" ./dev/ledgercheck

cleanup() {
  kill "${traffic:-}" "${inviter:-}" "${bd:-}" "${gh:-}" "${me:-}" "${sink:-}" \
    2>/dev/null || true
}
trap cleanup EXIT

fail() { echo "chaos-lane: FAIL: $*" >&2; exit 1; }

# The scratch stores, the founder's token, the catalog pair — the
# same fixtures signup-lane seeds.
echo '{}' > "$tmp/node-tokens.json"
echo '{}' > "$tmp/api-keys.json"
echo '{}' > "$tmp/member-tokens.json" && chmod 600 "$tmp/member-tokens.json"
"$tmp/guildhall" token issue --member founder --ledger "$tmp/ledger.db" \
  >"$tmp/founder-mtok.out" 2>/dev/null
founder_mtok=$(grep -o 'mt_[0-9a-f]*' "$tmp/founder-mtok.out") \
  || fail "the founder token mint printed no token"
"$tmp/guildhall" catalog keygen -o "$tmp/key.pem" >"$tmp/pub.pem" 2>/dev/null
cp dev/catalog.json "$tmp/catalog.json"

cat > "$tmp/engine.json" <<EOF
{"identity": "mock-engine b0", "url": "http://$engaddr", "parallel": 2, "models": [{"id": "mock-8b-q4", "container": "gguf", "path": "dev/weights", "quant": "q4_0", "context": 8192}]}
EOF

start_engine() {
  "$tmp/mockengine" --addr "$engaddr" --model mock-8b-q4 --parallel 2 \
    --token-delay 25ms &>"$tmp/mockengine.log" &
  me=$!
}
start_sink() {
  # The out file is truncated once at setup, not here: a restart
  # appends, so the final mail grep proves the leg across the whole
  # run, not only the stretch since the last sink kill.
  "$tmp/smtpsink" --addr "$sinkaddr" --out "$tmp/mail.log" \
    &>"$tmp/sink.log" &
  sink=$!
}
start_hall() {
  : > "$tmp/guildhall.log"
  "$tmp/guildhall" --addr "$addr" --auth \
    --node-tokens "$tmp/node-tokens.json" \
    --member-tokens "$tmp/member-tokens.json" \
    --api-keys "$tmp/api-keys.json" \
    --ledger "$tmp/ledger.db" --founder founder \
    --catalog "$tmp/catalog.json" --catalog-key "$tmp/key.pem" \
    --notify-email founder@hall.test --smtp-addr "$sinkaddr" \
    --smtp-from hall@hall.test \
    &>>"$tmp/guildhall.log" &
  gh=$!
}
start_daemon() {
  : > "$tmp/guild.log"
  "$tmp/guild" serve --hall "http://$addr" --state "$tmp/state" \
    &>>"$tmp/guild.log" &
  bd=$!
}

start_engine
: > "$tmp/mail.log"
start_sink
start_hall
for _ in $(seq 1 100); do grep -q "listening on" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "listening on" "$tmp/guildhall.log" \
  || fail "the guildhall never came up: $(cat "$tmp/guildhall.log")"

# One member's whole journey — invite, signup, attach, serve, an
# app's API key — so the traffic below is the real path: a member
# key through the relay, a member's node earning the credit leg.
GUILD_TOKEN="$founder_mtok" "$tmp/guild" invite draft --to cy@example.com \
  --name cy --reason "chaos passenger" --hall "http://$addr" \
  >"$tmp/invite.out" 2>"$tmp/invite.log" \
  || fail "cy's draft refused: $(cat "$tmp/invite.log")"
code=$(grep -o 'inv_[A-Z2-9]\{10\}' "$tmp/invite.out" | head -1) \
  || fail "cy's invitation carried no code"
cy_mtok=$(curl -s -H 'Accept: text/html' -X POST "http://$addr/signup/$code" \
  --data 'name=cy&agree=yes' | grep -o 'mt_[0-9a-f]*' | head -1) \
  || fail "cy's signup minted no token"

mkdir -p "$tmp/state"
cp "$tmp/engine.json" "$tmp/state/engine.json"
cp "$tmp/pub.pem" "$tmp/state/catalog.pub"
GUILD_TOKEN="$cy_mtok" "$tmp/guild" attach \
  --engine-url "http://$engaddr" \
  --model mock-8b-q4 --container gguf --path dev/weights \
  --quant q4_0 --context 8192 \
  --state "$tmp/state" \
  --hall "http://$addr" 2>"$tmp/attach.log" \
  || fail "guild attach refused: $(cat "$tmp/attach.log")"
start_daemon
for _ in $(seq 1 200); do grep -q "guildhall connected" "$tmp/guild.log" && break; sleep 0.1; done
grep -q "guildhall connected" "$tmp/guild.log" \
  || fail "the daemon never connected: $(cat "$tmp/guild.log")"

tok_out=$(GUILD_TOKEN="$cy_mtok" "$tmp/guild" issue --label chaosapp \
  --hall "http://$addr") || fail "guild issue failed"
tok=$(grep -o 'sk_[0-9a-f]*' <<<"$tok_out" | head -1) \
  || fail "the API key mint printed no token"

# chat_200: a full round trip — relay auth, routing, the engine,
# the metered answer. The convergence gate after every restart.
chat_200() {
  curl -s -o /dev/null -w '%{http_code}' --max-time 30 \
    -X POST "http://$addr/v1/chat/completions" \
    -H "Authorization: Bearer $tok" \
    -H 'content-type: application/json' \
    -d '{"model":"mock-8b-q4","stream":false,"messages":[{"role":"user","content":"hello guild"}]}'
}

# The traffic writers. Both tolerate the outages the kills cause —
# the point is what lands in the ledger, not what each request
# answered. The chat loop alternates streaming and plain bodies so
# both terminal paths take kills.
chat_ok=0; chat_err=0; invites_ok=0; invites_err=0
(
  i=0
  while true; do
    if [ $((i % 2)) -eq 0 ]; then
      body='{"model":"mock-8b-q4","stream":true,"messages":[{"role":"user","content":"hello guild"}]}'
    else
      body='{"model":"mock-8b-q4","stream":false,"messages":[{"role":"user","content":"hello guild a second time, with feeling"}]}'
    fi
    curl -s -o /dev/null --max-time 30 -X POST "http://$addr/v1/chat/completions" \
      -H "Authorization: Bearer $tok" \
      -H 'content-type: application/json' \
      -d "$body" && echo ok >>"$tmp/chat-results" \
      || echo err >>"$tmp/chat-results"
    i=$((i+1))
    sleep 0.3
  done
) & traffic=$!
(
  n=0
  while true; do
    GUILD_TOKEN="$founder_mtok" "$tmp/guild" invite draft \
      --to "chaos$n@example.com" --name "chaos$n" \
      --reason "chaos mail load" --hall "http://$addr" \
      >/dev/null 2>&1 && echo ok >>"$tmp/invite-results" \
      || echo err >>"$tmp/invite-results"
    n=$((n+1))
    sleep 1
  done
) & inviter=$!

# Let the stack come to serving before the first kill.
for _ in $(seq 1 200); do [ "$(chat_200)" = "200" ] && break; sleep 0.3; done
[ "$(chat_200)" = "200" ] || fail "the stack never served before the chaos rounds"

# The chaos rounds: pick a victim, kill it mid-traffic at a random
# moment, restart it, and gate on the stack serving again.
for round in $(seq 1 "$ROUNDS"); do
  victim=$((RANDOM % 4))
  case $victim in
    0) name=guildhall ;;
    1) name=daemon ;;
    2) name=engine ;;
    3) name=sink ;;
  esac
  delay=$(( (RANDOM % 25) + 5 ))
  frac="0.$(printf '%02d' "$delay")"
  echo "chaos-lane: round $round/$ROUNDS — killing $name in ${frac}s"
  sleep "$frac"
  case $name in
    guildhall) kill -9 "$gh" 2>/dev/null || true; wait "$gh" 2>/dev/null || true; sleep 0.2; start_hall ;;
    daemon)    kill -9 "$bd" 2>/dev/null || true; wait "$bd" 2>/dev/null || true; sleep 0.2; start_daemon ;;
    engine)    kill -9 "$me" 2>/dev/null || true; wait "$me" 2>/dev/null || true; sleep 0.2; start_engine ;;
    sink)      kill -9 "$sink" 2>/dev/null || true; wait "$sink" 2>/dev/null || true; sleep 0.2; start_sink ;;
  esac
  # Convergence: the guildhall answers first (its listener), the
  # daemon's reconnect backoff brings the node back, and the health
  # probe re-activates the engine — all of it behind one gate: a
  # served chat. The gate is bounded by wall time, not iteration
  # count: one attempt can itself block on a wedged stack, so 120s
  # of clock covers the worst backoff and probe windows whatever
  # the per-attempt latency.
  up=""
  deadline=$((SECONDS + 120))
  while [ $SECONDS -lt $deadline ]; do
    [ "$(chat_200)" = "200" ] && up=1 && break
    sleep 0.3
  done
  [ -n "$up" ] || fail "round $round: the stack never recovered after killing $name"
  echo "chaos-lane: round $round/$ROUNDS — $name killed, stack recovered"
done

# Quiesce before the verdict: the writers stop, and the guildhall
# with them — an orphaned curl's terminal path can still commit a
# journal entry under a live hall, and the referee's reads are
# separate queries, not one snapshot, so a writer interleaving them
# would read as a broken invariant on a healthy store. The kills
# stay SIGKILL, the rounds' own weapon: a graceful hall closes its
# ledger and checkpoints the WAL, and the referee must open the
# store exactly as the chaos left it.
kill "$traffic" "$inviter" 2>/dev/null || true
wait "$traffic" "$inviter" 2>/dev/null || true
kill -9 "$bd" "$gh" "$me" "$sink" 2>/dev/null || true
wait "$bd" "$gh" "$me" "$sink" 2>/dev/null || true
sleep 1
chat_ok=$(grep -c ok "$tmp/chat-results" || true)
chat_err=$(grep -c err "$tmp/chat-results" || true)
invites_ok=$(grep -c ok "$tmp/invite-results" || true)
invites_err=$(grep -c err "$tmp/invite-results" || true)
echo "chaos-lane: traffic — $chat_ok chats served, $chat_err dropped; $invites_ok invites minted, $invites_err dropped"
[ "$chat_ok" -gt 0 ] || fail "no chat ever served — the traffic loop is broken, the chaos verdict is void"
[ "$invites_ok" -gt 0 ] || fail "no invite ever minted — the mail leg never ran"

# The verdict: the ledger the kills left behind must open and hold
# every invariant. A kill between the metering row and its spend
# entry is a legal landing (billed nothing); a broken replay,
# a negative box, a spend with no row, or an unopenable store is
# the bug this lane exists to catch.
"$tmp/ledgercheck" --ledger "$tmp/ledger.db" \
  || fail "the ledger the chaos left behind is inconsistent"

# The mail leg survived too: at least one invitation mail landed in
# the sink across the kills and restarts.
grep -q "invite" "$tmp/mail.log" \
  || fail "no invitation mail survived in the sink"

echo "chaos-lane: PASS — $ROUNDS kills (seed $SEED), the stack recovered each time, the ledger held" >&2
