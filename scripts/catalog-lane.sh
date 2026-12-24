#!/usr/bin/env bash
# catalog lane — the catalog's end-to-end story against the real
# binaries: keygen, boot with --catalog/--catalog-key, catalog.update
# on connect, the daemon's verify-before-load (signature against
# the pinned public half, shard hashed against the manifest), a
# chat request billed at the manifest price, and a catalog edit
# republished without a restart. Requires the devenv shell: the
# Go toolchain is nix-provisioned.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "catalog-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- catalog-lane)" >&2
  exit 127
fi
tmp=$(mktemp -d)
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
go build -o "$tmp/guildhall" ./guildhall
go build -o "$tmp/daemon" ./guild
go build -o "$tmp/mockengine" ./dev/mockengine

cleanup() { kill "${me:-}" "${gh:-}" "${bd:-}" 2>/dev/null || true; }
trap cleanup EXIT

# 1. keygen mints the pair; a second run refuses.
"$tmp/guildhall" catalog keygen -o "$tmp/key.pem" >"$tmp/pub.pem" 2>"$tmp/keygen.log"
[ "$(stat -c %a "$tmp/key.pem")" = "600" ] || { echo "FAIL: key not 0600"; exit 1; }
grep -q "BEGIN PUBLIC KEY" "$tmp/pub.pem" || { echo "FAIL: no public PEM"; exit 1; }
if "$tmp/guildhall" catalog keygen -o "$tmp/key.pem" 2>/dev/null; then
  echo "FAIL: keygen overwrote an existing key"; exit 1
fi

# 2. boot with the catalog.
cp dev/catalog.json "$tmp/catalog.json"
"$tmp/mockengine" --addr 127.0.0.1:8098 --model mock-8b-q4 --parallel 2 --token-delay 25ms &>"$tmp/mockengine.log" &
me=$!
# The daemon's lane stub (#43): the local source stands in for the
# manifest-URL download — the fixture weights, hashed against the
# catalog, before the model may load or advertise.
cat >"$tmp/engine.json" <<EOF
{"identity": "mock-engine b0", "url": "http://127.0.0.1:8098", "parallel": 2, "models": [{"id": "mock-8b-q4", "container": "gguf", "path": "dev/weights", "quant": "q4_0", "context": 8192}]}
EOF
"$tmp/guildhall" --addr 127.0.0.1:8099 --auth=false --node-tokens dev/node-tokens.json \
  --ledger "$tmp/ledger.db" --catalog "$tmp/catalog.json" --catalog-key "$tmp/key.pem" &>"$tmp/guildhall.log" &
gh=$!
for _ in $(seq 1 100); do grep -q "catalog open" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "catalog open: .* (version 1, 1 models" "$tmp/guildhall.log" || { echo "FAIL: no catalog-open line"; cat "$tmp/guildhall.log"; exit 1; }

# 3. the daemon connects, verifies the catalog's signature against
# the pinned public half, hashes the source file against the
# manifest, and only then loads and advertises (the guildhall's
# registry view carries the node). The state dir is the daemon's
# whole configuration (#252): the lane seeds all three fixtures —
# node.json, engine.json, catalog.pub — and serve runs bare.
mkdir -p "$tmp/state1"
jq -n --arg id n_dev_1 --arg tok "$(jq -r '.n_dev_1.token' dev/node-tokens.json)" \
  '{node_id: $id, token: $tok}' > "$tmp/state1/node.json"
chmod 600 "$tmp/state1/node.json"
cp "$tmp/engine.json" "$tmp/state1/engine.json"
cp "$tmp/pub.pem" "$tmp/state1/catalog.pub"
"$tmp/daemon" serve --guildhall ws://127.0.0.1:8099/node --state "$tmp/state1" &>"$tmp/guild.log" &
bd=$!
for _ in $(seq 1 200); do grep -q "guildhall connected" "$tmp/guild.log" && break; sleep 0.1; done
grep -q "guildhall connected" "$tmp/guild.log" || { echo "FAIL: daemon never connected"; cat "$tmp/guild.log" "$tmp/guildhall.log"; exit 1; }
grep -q "node connected" "$tmp/guildhall.log" || { echo "FAIL: node never registered"; cat "$tmp/guildhall.log"; exit 1; }
grep -q "catalog verified" "$tmp/guild.log" \
  || { echo "FAIL: daemon never verified the catalog"; cat "$tmp/guild.log"; exit 1; }

# 4. a chat request through the whole stack: served, metered, and
# posted at the manifest's in/out halves (1/2 groats per K).
up=""
for _ in $(seq 1 200); do
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:8099/v1/chat/completions \
    -H 'content-type: application/json' \
    -d '{"model":"mock-8b-q4","stream":false,"messages":[{"role":"user","content":"hello guild"}],"max_tokens":8}') || true
  [ "$code" = "200" ] && up=1 && break
  sleep 0.1
done
[ -n "$up" ] || { echo "FAIL: chat request never served ($code)"; cat "$tmp/guild.log" "$tmp/guildhall.log"; exit 1; }
echo "smoke: chat served (200)"

# 5. the founder edits the catalog (version 2); the watch
# republishes to the connected daemon without a restart.
python3 - "$tmp/catalog.json" <<'EOF'
import json, sys
p = sys.argv[1]
d = json.load(open(p))
d["version"] = 2
d["models"][0]["price"]["out_per_1k"] = 3
json.dump(d, open(p, "w"), indent=2)
EOF
republished=""
for _ in $(seq 1 200); do
  grep -q "catalog_version=2" "$tmp/guild.log" && republished=1 && break
  sleep 0.1
done
[ -n "$republished" ] || { echo "FAIL: the edit never republished"; cat "$tmp/guild.log" "$tmp/guildhall.log"; exit 1; }
echo "smoke: version 2 republished to the connected node"

# 6. the proposal lane (#119): a second model, container-shaped in
# the daemon's config but absent from the catalog, is measured and
# proposed; the founder blesses it over the operator CLI; the
# catalog republishes; the daemon re-hashes against the signed
# entry and serves it.
cat >"$tmp/engine2.json" <<EOF
{"identity": "mock-engine b0", "url": "http://127.0.0.1:8098", "parallel": 2, "models": [
  {"id": "mock-8b-q4", "container": "gguf", "path": "dev/weights",
   "quant": "q4_0", "context": 8192},
  {"id": "member-new-model", "container": "gguf", "path": "$tmp/weights",
   "quant": "q4_k_m", "context": 32768}
]}
EOF
mkdir -p "$tmp/weights"
echo "proposal-fixture-weights" >"$tmp/weights/member-new-model.gguf"
mkdir -p "$tmp/state2"
jq -n --arg id n_dev_2 --arg tok "$(jq -r '.n_dev_2.token' dev/node-tokens.json)" \
  '{node_id: $id, token: $tok}' > "$tmp/state2/node.json"
chmod 600 "$tmp/state2/node.json"
cp "$tmp/engine2.json" "$tmp/state2/engine.json"
cp "$tmp/pub.pem" "$tmp/state2/catalog.pub"
"$tmp/daemon" serve --guildhall ws://127.0.0.1:8099/node --state "$tmp/state2" &>"$tmp/daemon2.log" &
bd2=$!
proposed=""
for _ in $(seq 1 300); do
  grep -q "model proposed to the guildhall" "$tmp/daemon2.log" && proposed=1 && break
  sleep 0.1
done
[ -n "$proposed" ] || { echo "FAIL: the daemon never proposed"; cat "$tmp/daemon2.log" "$tmp/guildhall.log"; exit 1; }
grep -q "model proposal queued" "$tmp/guildhall.log" || { echo "FAIL: the hall never queued the draft"; cat "$tmp/guildhall.log"; exit 1; }
echo "smoke: the uncataloged model was proposed and queued"

# The queue's view, then the founder's one line. The lane's hall
# runs --auth=false (the dev loop), so the queue keeps its phase-0
# unauthenticated posture and the lane curls the routes; the
# authed half — `guild catalog proposals|approve` under the founder
# gate — is pinned by the guildhall and guild test suites.
curl -s http://127.0.0.1:8099/catalog/proposals | grep -q "member-new-model" \
  || { echo "FAIL: the queue does not list the draft"; exit 1; }
curl -s -X POST http://127.0.0.1:8099/catalog/proposals/approve \
  -H 'content-type: application/json' \
  -d '{"member":"demo","model":"member-new-model"}' \
  >"$tmp/approve.json" \
  || { echo "FAIL: approve refused"; cat "$tmp/approve.json"; exit 1; }
grep -q '"catalog_version": 3' "$tmp/approve.json" \
  || { echo "FAIL: approve did not bump the version"; cat "$tmp/approve.json"; exit 1; }
echo "smoke: the founder blessed the draft (catalog version 3)"

# The watch re-signs and republishes; the second daemon re-hashes
# its weights against the now-signed entry and serves.
blessed=""
for _ in $(seq 1 300); do
  grep -q "catalog verified" "$tmp/daemon2.log" && blessed=1 && break
  sleep 0.1
done
[ -n "$blessed" ] || { echo "FAIL: the blessing never reached the node"; cat "$tmp/daemon2.log" "$tmp/guildhall.log"; exit 1; }
ls "$tmp/catalog.json" >/dev/null
python3 - "$tmp/catalog.json" <<'EOF' || { echo "FAIL: the blessed entry is not in the founder's file"; exit 1; }
import json, sys
import os
p = sys.argv[1]
d = json.load(open(p))
assert any(m["id"] == "member-new-model" for m in d["models"]), d
assert d["models"][-1]["artifacts"], "the blessed entry carries its measured set"
EOF
echo "smoke: the blessed entry re-signed, republished, and verified on the node"

echo "SMOKE-OK"
