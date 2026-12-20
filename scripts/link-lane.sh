#!/usr/bin/env bash
# link lane — the §2 device flow, end to end, against scratch
# processes (issue #20): a scratch guildhall with its own tokens
# file, a scratch beadle with an empty state dir, and this script
# as the approving member. Nothing touches the committed dev
# fixture — Mint writes into whatever -tokens points at, so the
# lane points it at a temp file. Binaries are built up front and
# run directly (not `go run` in the background: a go-run wrapper
# holds the lane's output pipe and its kill does not reach the
# child binary). Run: link-lane in the devenv shell — the Go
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
addr=127.0.0.1:8091
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/beadle" ./beadle
go build -o "$tmp/mockengine" ./dev/mockengine
# A scratch engine config: the lane's node comes up active —
# linked AND serving — not unhealthy-because-no-engine. The
# catalog loop (#43) is in the lane too: the guildhall signs
# the fixture manifest, the beadle pins the public half, and
# the model loads only after the signature and the shard hash
# pass (the committed fixture weights, hashed in place of a
# download).
go run ./guildhall catalog keygen -o "$tmp/key.pem" > "$tmp/pub.pem" 2>/dev/null
cp dev/catalog.json "$tmp/catalog.json"
cat > "$tmp/engine.json" <<'ENGINE'
{
  "identity": "mock-engine b0",
  "url": "http://127.0.0.1:8093",
  "parallel": 2,
  "models": [
    {"id": "mock-8b-q4", "container": "gguf", "path": "dev/weights",
     "quant": "q4_0", "context": 8192}
  ]
}
ENGINE
"$tmp/mockengine" -addr 127.0.0.1:8093 -model mock-8b-q4 -parallel 2 &> "$tmp/mockengine.log" &
me=$!
"$tmp/guildhall" -addr "$addr" -auth=false -tokens "$tmp/tokens.json" -catalog "$tmp/catalog.json" -catalog-key "$tmp/key.pem" &> "$tmp/guildhall.log" &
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
"$tmp/beadle" -guildhall "ws://$addr/node" -state "$tmp/beadle-state" -engine "$tmp/engine.json" -catalog-key "$tmp/pub.pem" &> "$tmp/beadle.log" &
bd=$!
code=""
for _ in $(seq 1 200); do
  code=$(grep -m1 -oE 'code [A-Z0-9-]+' "$tmp/beadle.log" 2>/dev/null | cut -d' ' -f2 || true)
  [ -n "$code" ] && break
  sleep 0.1
done
if [ -z "$code" ]; then
  echo "link-lane: no link code appeared" >&2
  cat "$tmp/beadle.log" "$tmp/guildhall.log" >&2
  exit 1
fi
echo "link-lane: beadle displayed code $code; approving as member demo" >&2
"$tmp/guildhall" link approve "$code" --member demo --addr "$addr"
ok=""
for _ in $(seq 1 200); do
  grep -q "guildhall connected" "$tmp/beadle.log" && ok=1 && break
  sleep 0.1
done
if [ -z "$ok" ]; then
  echo "link-lane: the beadle never authenticated after the grant" >&2
  cat "$tmp/beadle.log" "$tmp/guildhall.log" >&2
  exit 1
fi
echo "link-lane: linked, granted, authenticated — the flow works" >&2
echo "tokens file after the grant:" >&2
cat "$tmp/tokens.json" >&2
echo "guildhall log (the registry's view):" >&2
cat "$tmp/guildhall.log" >&2
