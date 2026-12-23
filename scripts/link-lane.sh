#!/usr/bin/env bash
# link lane — the §2 device flow and the contributor journey
# (issues #20, #157), end to end, against scratch processes: a
# scratch guildhall with its own stores, a scratch daemon (the
# machine joining) run by `guild serve`, and the approval issued
# from a second handle — a member token driving `guild link list`,
# `guild link approve`, and `guild link deny`. Nothing touches the
# committed dev fixture — Mint writes into whatever --tokens points
# at, so the lane points it at a temp file. Binaries are built up
# front and run directly (not `go run` in the background: a go-run
# wrapper holds the lane's output pipe and its kill does not reach
# the child binary). Run: link-lane in the devenv shell — the Go
# toolchain is nix-provisioned and exists only there.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "link-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- link-lane)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
tmp=$(mktemp -d)
echo '{}' > "$tmp/tokens.json"
echo '{}' > "$tmp/api-keys.json"
echo '{}' > "$tmp/member-tokens.json" && chmod 600 "$tmp/member-tokens.json"
addr=127.0.0.1:8091
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/guild" ./guild
go build -o "$tmp/mockengine" ./dev/mockengine
# The second handle: demo's member token, minted locally like every
# member's (#157) — the approval's credential.
"$tmp/guildhall" token issue --member demo --ledger "$tmp/ledger.db" \
  >"$tmp/demo-mtok.out" 2>/dev/null
demo_mtok=$(grep -o 'mt_[0-9a-f]*' "$tmp/demo-mtok.out")
# A scratch engine config: the lane's node comes up active —
# linked AND serving — not unhealthy-because-no-engine. The
# catalog loop (#43) is in the lane too: the guildhall signs
# the fixture manifest, the daemon pins the public half, and
# the model loads only after the signature and the shard hash
# pass (the committed fixture weights, hashed in place of a
# download).
go run ./guildhall catalog keygen -o "$tmp/key.pem" > "$tmp/pub.pem" 2>/dev/null
cp dev/catalog.json "$tmp/catalog.json"
cat > "$tmp/engine.json" <<'ENGINE'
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
"$tmp/mockengine" --addr 127.0.0.1:8092 --model mock-8b-q4 --parallel 2 &> "$tmp/mockengine.log" &
me=$!
"$tmp/guildhall" --addr "$addr" --tokens "$tmp/tokens.json" \
  --member-tokens "$tmp/member-tokens.json" --api-keys "$tmp/api-keys.json" \
  --ledger "$tmp/ledger.db" \
  --catalog "$tmp/catalog.json" --catalog-key "$tmp/key.pem" &> "$tmp/guildhall.log" &
gh=$!
cleanup() { kill "${me:-}" "${gh:-}" "${bd:-}" 2>/dev/null || true; }
trap cleanup EXIT
up=""
for _ in $(seq 1 100); do
  grep -q listening "$tmp/guildhall.log" && up=1 && break
  sleep 0.1
done
if [ -z "$up" ]; then
  echo "link-lane: the scratch guildhall never came up" >&2
  cat "$tmp/guildhall.log" >&2
  exit 1
fi
"$tmp/guild" serve --guildhall "ws://$addr/node" --state "$tmp/guild-state" --engine "$tmp/engine.json" --catalog-key "$tmp/pub.pem" &> "$tmp/guild.log" &
bd=$!
code=""
for _ in $(seq 1 200); do
  code=$(grep -m1 -oE 'code [A-Z0-9-]+' "$tmp/guild.log" 2>/dev/null | cut -d' ' -f2 || true)
  [ -n "$code" ] && break
  sleep 0.1
done
if [ -z "$code" ]; then
  echo "link-lane: no link code appeared" >&2
  cat "$tmp/guild.log" "$tmp/guildhall.log" >&2
  exit 1
fi
echo "link-lane: the machine displayed code $code; approving from the second handle" >&2
seen=$(GUILD_TOKEN="$demo_mtok" "$tmp/guild" link list --hall "http://$addr")
grep -q "$code" <<<"$seen" || { echo "link-lane: guild link list did not show $code" >&2; exit 1; }
GUILD_TOKEN="$demo_mtok" "$tmp/guild" link approve "$code" --hall "http://$addr"
ok=""
for _ in $(seq 1 200); do
  grep -q "guildhall connected" "$tmp/guild.log" && ok=1 && break
  sleep 0.1
done
if [ -z "$ok" ]; then
  echo "link-lane: the daemon never authenticated after the grant" >&2
  cat "$tmp/guild.log" "$tmp/guildhall.log" >&2
  exit 1
fi
echo "link-lane: linked, granted, authenticated — the flow works" >&2

# The deny path (#157): a second machine asks, the second handle
# refuses it, the code leaves the list, and no grant lands.
"$tmp/guild" serve --guildhall "ws://$addr/node" \
  --state "$tmp/guild-state-2" --engine "$tmp/engine.json" \
  --catalog-key "$tmp/pub.pem" &> "$tmp/guild2.log" &
bd2=$!
code2=""
for _ in $(seq 1 200); do
  code2=$(grep -m1 -oE 'code [A-Z0-9-]+' "$tmp/guild2.log" 2>/dev/null | cut -d' ' -f2 || true)
  [ -n "$code2" ] && break
  sleep 0.1
done
[ -n "$code2" ] || { echo "link-lane: the second machine never requested a link" >&2; exit 1; }
GUILD_TOKEN="$demo_mtok" "$tmp/guild" link deny "$code2" --hall "http://$addr" >/dev/null
sleep 1
after=$(GUILD_TOKEN="$demo_mtok" "$tmp/guild" link list --hall "http://$addr")
grep -q "$code2" <<<"$after" \
  && { echo "link-lane: a denied code still shows in the list" >&2; exit 1; }
grep -q "node linked" "$tmp/guildhall.log" \
  && n=$(grep -c "node linked" "$tmp/guildhall.log") \
  && [ "$n" = "1" ] \
  || { echo "link-lane: a denied machine got a grant" >&2; exit 1; }
kill "$bd2" 2>/dev/null || true
echo "link-lane: denied $code2 — it left the list, no grant landed" >&2

# The retraction's proof (#158): the retired member routes answer
# the house's fixed refusal — the mux's plain 404, no HTML, no
# member name echoed. The CLI is the only member act.
for retired in "/link/ABCD-1234" "/link/ABCD-1234/approve" "/account"; do
  code3=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
    -H 'Authorization: Bearer mt_deadbeef' "http://$addr$retired")
  [ "$code3" = "404" ] \
    || { echo "link-lane: retired route $retired answered $code3, want 404" >&2; exit 1; }
done
echo "link-lane: the retired routes answer 404 — no member HTML remains" >&2

echo "tokens file after the grant:" >&2
cat "$tmp/tokens.json" >&2
echo "guildhall log (the registry's view):" >&2
cat "$tmp/guildhall.log" >&2
