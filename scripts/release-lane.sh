#!/usr/bin/env bash
# release lane — the release channel's end-to-end story against the
# real binaries (issue #54, attach-only since #110): a release set
# staged and signed the way CI stages and signs it (engine-sign.sh,
# openssl, the guild key), the guildhall serving it from
# -release-dir, the guild.sh installer running against it under
# GUILD_INSTALL_ROOT, and the installed daemon dialing, requesting
# a link, and being approved — the unit's own ExecStart line, run
# directly with the test root prefixed.
#
# Pinned here: every served artifact matches the signed SHA256SUMS
# (fetch, then sha256sum -c), the installer refuses a tampered
# artifact with nothing installed, a guildhall refuses to boot on a
# tampered dir, -release-dir demands -catalog-key, and the manifest
# advertises the staged daemon set. The set is serving nodes only — there
# is no engine bundle to stage or install (#110).
#
# Requires the devenv shell: the Go toolchain is nix-provisioned.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "release-lane: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- release-lane)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
tmp=$(mktemp -d)
cleanup() {
	rm -rf "$tmp"
	kill "${me:-}" "${gh:-}" "${gh2:-}" "${bd:-}" 2>/dev/null || true
}
trap cleanup EXIT

version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
addr=127.0.0.1:8094

fail() { echo "release-lane: FAIL: $*" >&2; exit 1; }

echo "release-lane: building the stamped binaries" >&2
go build -ldflags "-X main.version=$version" -o "$tmp/guildhall" ./guildhall
go build -ldflags "-X main.version=$version" -o "$tmp/daemon" ./guild

echo "release-lane: staging the release set (daemon per platform)" >&2
rel="$tmp/release"
mkdir -p "$rel"
for platform in linux/amd64 linux/arm64 darwin/arm64; do
  goos=${platform%/*}
  goarch=${platform#*/}
  pack="$tmp/pack-$goos-$goarch"
  mkdir -p "$pack"
  CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch \
    go build -trimpath -ldflags "-X main.version=$version" -o "$pack/guild" ./guild
  tar czf "$rel/guild-$goos-$goarch.tar.gz" -C "$pack" guild
done
printf '%s\n' "$version" > "$rel/guild.version"

echo "release-lane: signing the set with the guild key (engine-sign.sh, the production path)" >&2
"$tmp/guildhall" catalog keygen -o "$tmp/key.pem" > "$rel/guild-engine-signing.pub" 2>/dev/null
ENGINE_SIGNING_KEY="$tmp/key.pem" ENGINE_SIGNING_PUB="$rel/guild-engine-signing.pub" \
  ./scripts/engine-sign.sh "$rel"

echo "release-lane: booting the guildhall as the release channel" >&2
echo '{}' > "$tmp/tokens.json"
echo '{}' > "$tmp/keys.json"
echo '{}' > "$tmp/api-tokens.json"
"$tmp/guildhall" -addr "$addr" -tokens "$tmp/tokens.json" \
  -member-keys "$tmp/keys.json" -api-tokens "$tmp/api-tokens.json" \
  -release-dir "$rel" -catalog-key "$tmp/key.pem" &> "$tmp/guildhall.log" &
gh=$!
up=""
for _ in $(seq 1 100); do
  grep -q "listening" "$tmp/guildhall.log" && up=1 && break
  sleep 0.1
done
[ -n "$up" ] || fail "the guildhall never came up: $(cat "$tmp/guildhall.log")"
grep -q "release channel open" "$tmp/guildhall.log" || fail "no release-channel boot line: $(cat "$tmp/guildhall.log")"

echo "release-lane: the installer's URL is stamped into the served script" >&2
script="$tmp/guild.sh"
curl -fsSL "http://$addr/guild.sh" -o "$script"
grep -q "__GUILDHALL_URL__" "$script" && fail "the served script still carries the placeholder"
grep -q "http://$addr" "$script" || fail "the served script does not carry the hall's URL"

echo "release-lane: every served artifact matches the signed SHA256SUMS" >&2
dl="$tmp/dl"
mkdir -p "$dl"
for f in "$rel"/*; do
  curl -fsSL "http://$addr/release/$(basename "$f")" -o "$dl/$(basename "$f")"
done
( cd "$dl" && sha256sum -c SHA256SUMS > /dev/null ) || fail "served artifacts do not match the signed sums"

echo "release-lane: the manifest advertises the staged daemon set" >&2
curl -fsSL "http://$addr/release/manifest.json" | jq -e \
  --arg v "$version" \
  '.guild.version == $v
   and (.guild.platforms | map(.os + "/" + .arch) | sort) == ["darwin/arm64", "linux/amd64", "linux/arm64"]
   and .engines == null' \
  > /dev/null || fail "manifest does not advertise the staged set"

echo "release-lane: -release-dir without -catalog-key is refused" >&2
if "$tmp/guildhall" -addr 127.0.0.1:8095 -auth=false -tokens "$tmp/tokens.json" \
    -release-dir "$rel" 2> "$tmp/nogate.log"; then
  fail "the guildhall booted with -release-dir but no -catalog-key"
fi
grep -q "needs -catalog-key" "$tmp/nogate.log" || fail "the pairing gate's message is missing: $(cat "$tmp/nogate.log")"

echo "release-lane: a tampered release dir refuses the boot" >&2
bad="$tmp/bad-release"
cp -r "$rel" "$bad"
printf 'x' >> "$bad/guild-linux-amd64.tar.gz"
"$tmp/guildhall" -addr 127.0.0.1:8096 -auth=false -tokens "$tmp/tokens.json" \
  -release-dir "$bad" -catalog-key "$tmp/key.pem" &> "$tmp/tampered.log" &
gh2=$!
sleep 1
kill -0 "$gh2" 2>/dev/null && fail "the guildhall booted on a tampered dir"
grep -q "sha256 mismatch" "$tmp/tampered.log" || fail "the tampered boot did not name the mismatch: $(cat "$tmp/tampered.log")"

echo "release-lane: running the installer under the test root (attach, #110)" >&2
inst="$tmp/root"
GUILD_INSTALL_ROOT="$inst" sh "$script" --yes \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b \
  --container gguf --path /srv/models/qwen3-32b \
  --quant q4_k_m --context 32768 "http://$addr" \
  &> "$tmp/install.log" || fail "the installer failed: $(cat "$tmp/install.log")"
grep -q "verified: signature + checksums pass" "$tmp/install.log" || fail "no verification line: $(cat "$tmp/install.log")"
test -x "$inst/usr/local/bin/guild" || fail "the daemon binary did not install"
jq -e '.url == "http://127.0.0.1:8000" and .identity == "attached" and .models[0].id == "qwen3-32b" and .models[0].container == "gguf" and .models[0].quant == "q4_k_m" and .models[0].context == 32768' \
  "$inst/var/lib/inferguild/engine.json" > /dev/null \
  || fail "the installed engine config is wrong: $(cat "$inst/var/lib/inferguild/engine.json")"

echo "release-lane: a model with no container is refused (#147)" >&2
if GUILD_INSTALL_ROOT="$tmp/root-nofacts" sh "$script" --yes \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b "http://$addr" \
  &> "$tmp/nofacts.log"; then
  fail "the installer accepted an id-only model"
fi
grep -q "container" "$tmp/nofacts.log" \
  || fail "the refusal does not name the container floor: $(cat "$tmp/nofacts.log")"
grep -q "User=guild" "$inst/etc/systemd/system/guild.service" \
  || fail "the unit does not name the dedicated user"

echo "release-lane: no --engine-url is refused — attach-only (#110)" >&2
if GUILD_INSTALL_ROOT="$tmp/root-nourl" sh "$script" --yes "http://$addr" &> "$tmp/nourl.log"; then
  fail "the installer ran without an engine URL"
fi
grep -q "attach-only" "$tmp/nourl.log" \
  || fail "the refusal does not name the attach-only rule: $(cat "$tmp/nourl.log")"
test ! -e "$tmp/root-nourl/usr/local/bin/guild" \
  || fail "the refused install wrote files"

echo "release-lane: a tampered artifact refuses the install, touching nothing" >&2
cp "$rel/guild-linux-amd64.tar.gz" "$tmp/keep.tar.gz"
printf 'x' >> "$rel/guild-linux-amd64.tar.gz"
if GUILD_INSTALL_ROOT="$tmp/root2" sh "$script" --yes \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b \
  --container gguf --path /srv/models/qwen3-32b \
  --quant q4_k_m --context 32768 "http://$addr" \
  &> "$tmp/tamper-install.log"; then
  fail "the installer accepted a tampered artifact"
fi
grep -q "checksum does not match" "$tmp/tamper-install.log" \
  || fail "the installer did not name the checksum refusal: $(cat "$tmp/tamper-install.log")"
test -f "$inst/usr/local/bin/guild" || fail "the refusal disturbed the earlier install"
cp "$tmp/keep.tar.gz" "$rel/guild-linux-amd64.tar.gz"

echo "release-lane: attach mode — the daemon points at an engine the member runs" >&2
att="$tmp/root-attach"
GUILD_INSTALL_ROOT="$att" sh "$script" --yes --engine-url http://127.0.0.1:8000 \
  --model qwen3-32b --container gguf --path /srv/models/qwen3-32b \
  --quant q4_k_m --context 32768 "http://$addr" &> "$tmp/attach.log" ||
  fail "the attach install failed: $(cat "$tmp/attach.log")"
grep -q "attach to your engine at http://127.0.0.1:8000" "$tmp/attach.log" \
  || fail "the attach install did not name the attach path: $(cat "$tmp/attach.log")"
test ! -e "$att/var/lib/inferguild/engines" || fail "attach mode installed a bundle"
jq -e '.url == "http://127.0.0.1:8000" and .identity == "attached" and (.models | length) == 1 and .models[0].id == "qwen3-32b" and ((.command // []) | length) == 0' \
  "$att/var/lib/inferguild/engine.json" > /dev/null \
  || fail "the attach engine config is wrong: $(cat "$att/var/lib/inferguild/engine.json")"
echo "release-lane: attach mode takes several models behind the one URL (the map, #81)" >&2
GUILD_INSTALL_ROOT="$tmp/root-attach2" sh "$script" --yes --engine-url http://127.0.0.1:8000 \
  --model qwen3-32b --container gguf --path /srv/models/qwen3-32b \
  --quant q4_k_m --context 32768 \
  --model gpt-oss-20b --container safetensors --path /srv/models/gpt-oss-20b \
  --quant fp8 --context 16384 "http://$addr" &> "$tmp/attach-map.log" \
  || fail "the multi-model attach install failed: $(cat "$tmp/attach-map.log")"
jq -e '.url == "http://127.0.0.1:8000" and (.models | length) == 2 and .models[0].id == "qwen3-32b" and .models[1].id == "gpt-oss-20b"' \
  "$tmp/root-attach2/var/lib/inferguild/engine.json" > /dev/null \
  || fail "the multi-model attach config is wrong: $(cat "$tmp/root-attach2/var/lib/inferguild/engine.json")"

echo "release-lane: the installed daemon dials — the unit's ExecStart, run under the test root" >&2
# The unit's ExecStart is exactly this command with unprefixed
# paths; under the test root the same line runs against the staged
# install (the systemd-enable path itself is exercised on a real
# member machine, not in this lane).
exec_line=$(sed -n 's/^ExecStart=//p' "$inst/etc/systemd/system/guild.service")
exec_line=$(printf '%s' "$exec_line" | sed \
  -e "s|/usr/local/bin|$inst/usr/local/bin|g" \
  -e "s|/var/lib/inferguild|$inst/var/lib/inferguild|g" \
  -e "s|/etc/inferguild|$inst/etc/inferguild|g")
eval "$exec_line" &> "$tmp/guild.log" &
bd=$!
code=""
for _ in $(seq 1 200); do
  code=$(grep -m1 -oE 'code [A-Z0-9-]+' "$tmp/guild.log" 2>/dev/null | cut -d' ' -f2 || true)
  [ -n "$code" ] && break
  sleep 0.1
done
[ -n "$code" ] || fail "the installed daemon never requested a link: $(cat "$tmp/guild.log")"
echo "release-lane: approving the machine (code $code) as member demo, under the member key" >&2
demo_key=$("$tmp/guildhall" key issue --member demo --keys "$tmp/keys.json")
GUILD_KEY="$demo_key" "$tmp/daemon" link approve "$code" -hall "http://$addr" > /dev/null
ok=""
for _ in $(seq 1 200); do
  grep -q "guildhall connected" "$tmp/guild.log" && ok=1 && break
  sleep 0.1
done
[ -n "$ok" ] || fail "the installed daemon never authenticated after the grant: $(cat "$tmp/guild.log" "$tmp/guildhall.log")"

echo "release-lane: install, verify, serve, dial — the release channel works end to end" >&2
