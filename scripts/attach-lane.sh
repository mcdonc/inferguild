#!/usr/bin/env bash
# attach lane — `guild attach` and the node journey (#242), end to
# end against scratch processes: a scratch guildhall with its own
# ledger, the founder's member token, `guild attach` minting the
# node identity and writing the engine config in one command, and
# the daemon serving on its first hello — no code, no poll, no
# waiting phase. The second half pins the discard path: a revoked
# identity is discarded on the next connect, and the daemon says
# the fix is attach. Binaries are built up front and run directly
# (not `go run` in the background: a go-run wrapper holds the
# lane's output pipe and its kill does not reach the child
# binary). Run: attach-lane in the devenv shell — the Go toolchain
# is nix-provisioned and exists only there.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "attach-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- attach-lane)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
tmp=$(mktemp -d)
cleanup() { kill "${me:-}" "${gh:-}" "${bd:-}" 2>/dev/null || true; }
trap cleanup EXIT
fail() { echo "attach-lane: FAIL: $*" >&2; exit 1; }

addr=127.0.0.1:8091
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild
go build -o "$tmp/mockengine" ./dev/mockengine

# The founder's member token, minted locally like every member's
# (#157) — the attach command's credential.
"$tmp/guildhall" token issue --member demo --ledger "$tmp/ledger.db" \
  >"$tmp/demo-mtok.out" 2>/dev/null
demo_mtok=$(grep -o 'mt_[0-9a-f]*' "$tmp/demo-mtok.out") \
  || fail "the member token mint printed no token"

# The catalog the lane's node serves: the guildhall signs the
# fixture manifest, the daemon pins the public half, and the model
# loads only after the signature and the shard hash pass.
go run ./guildhall catalog keygen -o "$tmp/key.pem" > "$tmp/pub.pem" 2>/dev/null
cp dev/catalog.json "$tmp/catalog.json"

# The state dir is the daemon's whole configuration (#252), and the
# lane seeds it fixtures-first — one shape, fixtures included:
# engine.json (attach merges the model into it, the identity it
# carries stands) and catalog.pub (the pin-once guard: a standing
# pin is never overwritten, so attach skips the release route the
# scratch hall does not serve). node.json is not a fixture — the
# mint below writes it.
mkdir -p "$tmp/guild-state"
cat > "$tmp/guild-state/engine.json" <<'ENGINE'
{
  "identity": "mock-engine b0",
  "url": "http://127.0.0.1:8092",
  "parallel": 2,
  "models": [
    {"id": "mock-8b-q4", "container": "gguf", "path": "dev/weights",
     "quant": "q4_0", "context": 8192}
  ]
}
ENGINE
cp "$tmp/pub.pem" "$tmp/guild-state/catalog.pub"

"$tmp/mockengine" --addr 127.0.0.1:8092 --model mock-8b-q4 --parallel 2 &> "$tmp/mockengine.log" &
me=$!
"$tmp/guildhall" --addr "$addr" --ledger "$tmp/ledger.db" \
  --catalog "$tmp/catalog.json" --catalog-key "$tmp/key.pem" &> "$tmp/guildhall.log" &
gh=$!
up=""
for _ in $(seq 1 100); do
  grep -q listening "$tmp/guildhall.log" && up=1 && break
  sleep 0.1
done
[ -n "$up" ] || fail "the scratch guildhall never came up: $(cat "$tmp/guildhall.log")"

# The one command: attach mints the identity (the member token
# piped on stdin — never argv) and merges the model into the seeded
# engine config. No --engine and no --catalog-key: the state dir's
# own files are the defaults (#252).
GUILD_TOKEN="$demo_mtok" "$tmp/guild" attach \
  --engine-url http://127.0.0.1:8092 \
  --model mock-8b-q4 --container gguf --path dev/weights \
  --quant q4_0 --context 8192 \
  --state "$tmp/guild-state" \
  --hall "http://$addr" 2>"$tmp/attach.log" \
  || fail "guild attach refused: $(cat "$tmp/attach.log")"
grep -q "this machine is n_" "$tmp/attach.log" \
  || fail "attach never named the minted identity: $(cat "$tmp/attach.log")"
grep -q '"identity": "mock-engine b0"' "$tmp/guild-state/engine.json" \
  || fail "attach did not keep the seeded engine config"
grep -q '"mock-8b-q4"' "$tmp/guild-state/engine.json" \
  || fail "attach did not merge the model into the engine config"
[ -f "$tmp/guild-state/node.json" ] \
  || fail "attach wrote no node.json"
grep -q 'ntok_' "$tmp/guild-state/node.json" \
  || fail "node.json carries no node token"
# The pin-once guard: the standing catalog.pub survives, and the
# serve line carries no config flags (#252).
cmp -s "$tmp/guild-state/catalog.pub" "$tmp/pub.pem" \
  || fail "attach overwrote the standing trust root"
grep -q "keeps its catalog trust root" "$tmp/attach.log" \
  || fail "attach never named the standing pin: $(cat "$tmp/attach.log")"
grep -q "guild serve --guildhall ws://$addr/node --state $tmp/guild-state" "$tmp/attach.log" \
  || fail "the serve line lost its shape: $(cat "$tmp/attach.log")"

# The daemon serves on its first hello — the identity attach minted,
# the config and the trust root read from the state dir alone.
"$tmp/guild" serve --guildhall "ws://$addr/node" \
  --state "$tmp/guild-state" &> "$tmp/guild.log" &
bd=$!
ok=""
for _ in $(seq 1 200); do
  grep -q "guildhall connected" "$tmp/guild.log" && ok=1 && break
  sleep 0.1
done
[ -n "$ok" ] || fail "the daemon never authenticated with the minted identity: $(cat "$tmp/guild.log")"
echo "attach-lane: minted, connected, serving — the one-command journey works" >&2

# The discard path: the founder revokes the identity (the row
# dies), the daemon's next hello fails auth, and the dialer
# discards the spent secret — naming `guild attach` as the fix,
# never re-entering a dead flow.
"$tmp/guildhall" member disable demo --ledger "$tmp/ledger.db" \
  >/dev/null 2>&1 || true
kill "$bd" 2>/dev/null || true
"$tmp/guild" serve --guildhall "ws://$addr/node" \
  --state "$tmp/guild-state" &> "$tmp/guild2.log" &
bd=$!
gone=""
for _ in $(seq 1 200); do
  grep -q "stored node token rejected" "$tmp/guild2.log" && gone=1 && break
  sleep 0.1
done
[ -n "$gone" ] || fail "the daemon never discarded the revoked identity: $(cat "$tmp/guild2.log")"
[ ! -f "$tmp/guild-state/node.json" ] \
  || fail "a rejected identity survived in the state dir"
kill "$bd" 2>/dev/null || true
echo "attach-lane: a revoked identity is discarded, and attach is the named fix" >&2

echo "attach output:" >&2
cat "$tmp/attach.log" >&2
echo "guildhall log (the registry's view):" >&2
grep -E "node minted|node connected|node disconnected" "$tmp/guildhall.log" >&2
