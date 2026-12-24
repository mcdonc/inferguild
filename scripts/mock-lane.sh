#!/usr/bin/env bash
# mock lane — the e2e harness's hermetic half (issue #57): the real
# guildhall, the real daemon, and the real engine supervisor around
# the fake llama-server, pinned to the protocol facts CI must never
# regress — the dial → chat → meter cycle.
#
# Pinned here: the SSE stream's shape (role chunk, content deltas,
# finish stop, usage chunk, [DONE]) and its exact text; the
# non-streaming body's content and usage; a client walking away
# mid-stream (the next chat still works — the daemon survived); and
# the meter — the account status route (#55) reading a balance that
# moved by the pinned groats the fixture's chats bill.
#
# The catalog dance mirrors catalog-lane.sh: the lane mints a key,
# the guildhall signs the dev catalog with it, and the daemon
# verifies and hashes before the mock engine may serve — the trust
# boundary stays in the path even where the engine is a stub.
#
# Requires the devenv shell: the Go toolchain is nix-provisioned.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "mock-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- mock-lane)" >&2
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

fail() { echo "mock-lane: FAIL: $*" >&2; exit 1; }
gh_addr=127.0.0.1:8096
me_addr=127.0.0.1:8097

# The node-tokens fixture is dev/node-tokens.json itself: the node maps to the
# member demo, and with --auth=false the gateway's client-side
# member is dev — the double entry's two halves, two members, the
# shape the meter pin below reads (the serving member's numbers
# through the account status route, #55).
nodeTokens=dev/node-tokens.json

# 1. the catalog trust boundary: a fresh key, the guildhall signing
# the dev catalog, the daemon verifying against the pinned public
# half before the model may load or advertise.
"$tmp/guildhall" catalog keygen -o "$tmp/key.pem" >"$tmp/pub.pem" 2>"$tmp/keygen.log"
cp dev/catalog.json "$tmp/catalog.json"
"$tmp/mockengine" --addr "$me_addr" --model mock-8b-q4 --parallel 2 --token-delay 25ms &>"$tmp/mockengine.log" &
me=$!
cat >"$tmp/engine.json" <<EOF
{"identity": "mock-engine b0", "url": "http://$me_addr", "parallel": 2, "models": [{"id": "mock-8b-q4", "container": "gguf", "path": "dev/weights", "quant": "q4_0", "context": 8192}]}
EOF
"$tmp/guildhall" --addr "$gh_addr" --auth=false --node-tokens "$nodeTokens" \
  --ledger "$tmp/ledger.db" --catalog "$tmp/catalog.json" --catalog-key "$tmp/key.pem" &>"$tmp/guildhall.log" &
gh=$!
for _ in $(seq 1 100); do grep -q "catalog open" "$tmp/guildhall.log" && break; sleep 0.1; done
grep -q "catalog open" "$tmp/guildhall.log" || fail "guildhall never opened its catalog"

# 2. the dial: the daemon connects, verifies, hashes, advertises.
# The state dir is the daemon's whole configuration (#252): the
# lane seeds all three fixtures and serve runs bare.
mkdir -p "$tmp/state1"
jq -n --arg id n_dev_1 --arg tok "$(jq -r '.n_dev_1.token' "$nodeTokens")" \
  '{node_id: $id, token: $tok}' > "$tmp/state1/node.json"
chmod 600 "$tmp/state1/node.json"
cp "$tmp/engine.json" "$tmp/state1/engine.json"
cp "$tmp/pub.pem" "$tmp/state1/catalog.pub"
"$tmp/daemon" serve --guildhall "ws://$gh_addr/node" --state "$tmp/state1" &>"$tmp/guild.log" &
bd=$!
for _ in $(seq 1 200); do grep -q "guildhall connected" "$tmp/guild.log" && break; sleep 0.1; done
grep -q "guildhall connected" "$tmp/guild.log" || fail "daemon never connected"
chat() { curl -s -m 30 -X POST "http://$gh_addr/v1/chat/completions" -H 'content-type: application/json' -d "$1"; }

# The node advertises only after the supervisor's first probe and
# benchmark pass — connected is not serving. Every chat below waits
# for the first 200 body instead of racing the advertisement.
serve_ok() { # $1 = request body; echoes the response once it is a served one
  local out code
  for _ in $(seq 1 200); do
    out=$(chat "$1")
    if echo "$out" | grep -q '"choices"\|^data: '; then echo "$out"; return 0; fi
    sleep 0.1
  done
  echo "$out"
}

# 3. the meter's before picture: the seeded dev member's numbers,
# before any chat, read through the account status route (#55) with
# the node's own token.
status() { curl -s -m 30 "http://$gh_addr/account/status" -H "X-Guild-Node: n_dev_1" -H "Authorization: GuildNode ntok_dev1_localhost_only"; }
before=$(status)
[ -n "$before" ] || fail "account status never answered"
echo "before: $before"

# 4. the streaming chat: role chunk, content deltas, finish stop,
# usage chunk, [DONE] — and the exact text, four mock tokens.
stream=$(serve_ok '{"model":"mock-8b-q4","stream":true,"messages":[{"role":"user","content":"hello guild"}],"max_tokens":4}')
python3 - "$stream" <<'EOF' || fail "stream shape wrong"
import json, sys
lines = [l for l in sys.argv[1].splitlines() if l.startswith("data: ")]
assert lines, "no SSE payloads"
assert lines[-1] == "data: [DONE]", f"last payload {lines[-1]!r}"
payloads = [json.loads(l[6:]) for l in lines[:-1]]
role = payloads[0]["choices"][0]["delta"].get("role")
assert role == "assistant", f"first delta role {role!r}"
text = "".join(p["choices"][0]["delta"].get("content") or "" for p in payloads if p["choices"])
assert text == "mockmockmockmock", f"streamed text {text!r}"
finish = payloads[-2]["choices"][0].get("finish_reason")
assert finish == "stop", f"finish_reason {finish!r}"
usage = payloads[-1].get("usage") or {}
assert usage.get("completion_tokens") == 4, f"usage chunk {usage!r}"
EOF
echo "stream: shape and text pinned"

# 5. the non-streaming body: same text, honest usage.
body=$(serve_ok '{"model":"mock-8b-q4","stream":false,"messages":[{"role":"user","content":"hello guild"}],"max_tokens":4}')
python3 - "$body" <<'EOF' || fail "non-stream body wrong"
import json, sys
d = json.loads(sys.argv[1])
content = d["choices"][0]["message"]["content"]
assert content == "mockmockmockmock", f"content {content!r}"
u = d.get("usage") or {}
assert u.get("completion_tokens") == 4, f"usage {u!r}"
EOF
echo "non-stream: content and usage pinned"

# 6. the meter: the serving member's earnings moved by exactly the
# groats the two completed chats credit — the dial → chat → meter
# cycle's last leg, read through the account status route (#55). The
# window may post a beat after the response, so poll.
#
# The numbers, for the record: dev/catalog.json prices mock-8b-q4 at
# 1 groat in / 2 groats out per 1k tokens; the gateway's
# ApproxCounter counts the request's re-rendered message and the 16
# delivered bytes; Billing.cost rounds up once over the whole job —
# ceil((in·1 + out·2)/1000) — so each of these small chats is 1
# grot, and the two together credit the node's member exactly 2.
# The client half of the double entry is dev's spend, net zero
# across the whole journal (the balance read: earnings ARE the
# member's balance movement here — daemon carries no spends). Re-pin
# if the fixture's prompt, max_tokens, or price moves.
delta=""
for _ in $(seq 1 100); do
  after=$(status)
  delta=$(python3 -c "
import json, sys
b, a = json.loads('''$before'''), json.loads('''$after''')
if a['earnings'] == a['balance']:
    print(a['earnings'] - b['earnings'])" 2>/dev/null || true)
  [ "$delta" = "2" ] && break
  sleep 0.1
done
[ "$delta" = "2" ] || fail "earnings moved by '$delta' groats, want exactly 2 (before: $before after: $after)"
echo "meter: two chats credited the serving member exactly 2 groats"

# 7. a client walking away mid-stream: the daemon must survive the
# abandoned job and serve the next chat (the cancel propagated —
# the engine-side half is the Go e2e test's assertion; here the
# daemon's survival is the pin). The abandoned stream bills what
# was delivered before the walk-away, and the survival chat bills
# its own grot — both real charges, and neither is pinned to an
# exact size (how much landed before the disconnect is timing, not
# protocol), so this section asserts growth, not a number.
curl -s --max-time 1 -X POST "http://$gh_addr/v1/chat/completions" -H 'content-type: application/json' \
  -d '{"model":"mock-8b-q4","stream":true,"messages":[{"role":"user","content":"hello guild"}],"max_tokens":400}' >/dev/null || true
after_cancel=$(chat '{"model":"mock-8b-q4","stream":false,"messages":[{"role":"user","content":"still there"}],"max_tokens":4}')
echo "$after_cancel" | grep -q '"completion_tokens":4' || fail "daemon did not survive an abandoned stream"
final=$(status)
echo "final: $final"
python3 - "$after" "$final" "$before" <<'EOF' || fail "abandoned stream never billed"
import json, sys
mid, fin, before = json.loads(sys.argv[1]), json.loads(sys.argv[2]), json.loads(sys.argv[3])
assert fin['balance'] > mid['balance'], f"abandoned stream billed nothing: {mid['balance']} -> {fin['balance']}"
assert fin['earnings'] == fin['balance'] - before['balance'], "earnings must equal the credited total"
EOF
echo "meter: the abandoned stream and its survival chat billed"

echo "SMOKE-OK"
