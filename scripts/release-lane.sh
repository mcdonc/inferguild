#!/usr/bin/env bash
# release lane — the release channel's end-to-end story against the
# real binaries (issue #54, attach-only since #110): a release set
# staged the way the release workflow stages it (tarballs, version
# stamp, pinned key, checksums), the guildhall serving it from
# --release-dir, the set fetched and verified the way a bare
# machine does, `guild attach` minting the identity against it and
# pinning the trust root from the same channel (#252), and the
# daemon dialing on the bare serve line — the unit's own ExecStart line, run directly with the test root
# prefixed (#242: guild.sh is retired; the binary the member runs
# attach from is the installer).
#
# Pinned here: every served artifact matches the SHA256SUMS (fetch,
# then sha256sum -c), a guildhall refuses to boot on a tampered
# dir, the manifest advertises the staged daemon set, /guild-recipe
# 301s to the docs recipe page, and the docs' fetch fences run
# against the served set (#596). The set is serving nodes
# only — there is no engine bundle to stage or install (#110).
#
# Requires the devenv shell: the Go toolchain is nix-provisioned.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
scratch_dir

version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
addr=127.0.0.1:8094

echo "release-lane: building the stamped binaries" >&2
go build -ldflags "-X main.version=$version" -o "$tmp/guildhall" ./guildhall
go build -ldflags "-X main.version=$version" -o "$tmp/daemon" ./guild

echo "release-lane: staging the release set (both binaries per platform)" >&2
rel="$tmp/release"
mkdir -p "$rel"
for platform in \
  linux/amd64 linux/arm64 darwin/arm64 windows/amd64 windows/arm64; do
  goos=${platform%/*}
  goarch=${platform#*/}
  # Windows tarballs carry a .exe; the others stay bare — the same
  # shape the workflow's build step packs.
  ext=""
  [ "$goos" = windows ] && ext=".exe"
  pack="$tmp/pack-$goos-$goarch"
  mkdir -p "$pack"
  for cmd in guild guildhall; do
    CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch \
      go build -trimpath -ldflags "-X main.version=$version" \
      -o "$pack/$cmd$ext" ./$cmd
    tar czf "$rel/$cmd-$goos-$goarch.tar.gz" -C "$pack" "$cmd$ext"
  done
done
printf '%s\n' "$version" > "$rel/guild.version"

echo "release-lane: finishing the set (key, version, checksums)" >&2
cp keys/guild-engine-signing.pub "$rel/"
(cd "$rel" && sha256sum *.tar.gz guild.version > SHA256SUMS)

echo "release-lane: booting the guildhall as the release channel" >&2
echo '{}' > "$tmp/node-tokens.json"
echo '{}' > "$tmp/member-tokens.json"
echo '{}' > "$tmp/api-keys.json"
"$tmp/guildhall" --addr "$addr" --node-tokens "$tmp/node-tokens.json" \
  --member-tokens "$tmp/member-tokens.json" --api-keys "$tmp/api-keys.json" \
  --ledger "$tmp/ledger.db" --founder demo \
  --release-dir "$rel" &> "$tmp/guildhall.log" &
gh=$!
up=""
for _ in $(seq 1 100); do
  grep -q "listening" "$tmp/guildhall.log" && up=1 && break
  sleep 0.1
done
[ -n "$up" ] || fail "the guildhall never came up: $(cat "$tmp/guildhall.log")"
grep -q "release channel open" "$tmp/guildhall.log" || fail "no release-channel boot line: $(cat "$tmp/guildhall.log")"

echo "release-lane: the served installer route is gone (#242)" >&2
sc=$(curl -s -o /dev/null -w '%{http_code}' "http://$addr/guild.sh")
[ "$sc" = "404" ] || fail "guild.sh answered $sc, want the retired 404"

echo "release-lane: every served artifact matches the SHA256SUMS" >&2
dl="$tmp/dl"
mkdir -p "$dl"
for f in "$rel"/*; do
  curl -fsSL "http://$addr/release/$(basename "$f")" -o "$dl/$(basename "$f")"
done
( cd "$dl" && sha256sum -c SHA256SUMS > /dev/null ) || fail "served artifacts do not match the sums"

echo "release-lane: the manifest advertises the staged set" >&2
curl -fsSL "http://$addr/release/manifest.json" | jq -e \
  --arg v "$version" \
  '.guild.version == $v
   and (.guild.platforms | map(.os + "/" + .arch) | sort) == ["darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64"]
   and .engines == null' \
  > /dev/null || fail "manifest does not advertise the staged set"

echo "release-lane: the index page lists the served set (#464)" >&2
idx=$(curl -fsSL "http://$addr/release/")
for f in "$rel"/*.tar.gz; do
  base=$(basename "$f")
  echo "$idx" | grep -q "href=\"$base\"" \
    || fail "the index page does not link $base"
done
echo "$idx" | grep -q "href=\"SHA256SUMS\"" \
  || fail "the index page does not link SHA256SUMS"
sc=$(curl -s -o /dev/null -w '%{http_code}' "http://$addr/release")
[ "$sc" = "301" ] \
  || fail "the bare /release answered $sc, want the 301 to the index"

echo "release-lane: a tampered release dir refuses the boot" >&2
bad="$tmp/bad-release"
cp -r "$rel" "$bad"
printf 'x' >> "$bad/guild-linux-amd64.tar.gz"
"$tmp/guildhall" --addr 127.0.0.1:8096 --auth=false --node-tokens "$tmp/node-tokens.json" \
  --ledger "$tmp/ledger2.db" \
  --release-dir "$bad" &> "$tmp/tampered.log" &
gh2=$!
sleep 1
kill -0 "$gh2" 2>/dev/null && fail "the guildhall booted on a tampered dir"
grep -q "sha256 mismatch" "$tmp/tampered.log" || fail "the tampered boot did not name the mismatch: $(cat "$tmp/tampered.log")"

echo "release-lane: the recipe left the hall — /guild-recipe 301s to the docs page (#596)" >&2
sc=$(curl -s -o /dev/null -w '%{http_code}' "http://$addr/guild-recipe")
[ "$sc" = "301" ] || fail "the recipe route answered $sc, want the 301"
loc=$(curl -s -o /dev/null -w '%{redirect_url}' "http://$addr/guild-recipe")
[ "$loc" = "https://mcdonc.github.io/inferguild/recipe/" ] \
  || fail "the recipe route points at $loc, want the docs recipe page"

echo "release-lane: the recipe's own fetch step runs as written (pass and tamper)" >&2
# The recipe is a docs page now (#596): cut out step 1's indented
# block from docs/recipe.md, substitute the lane's hall for the
# GitHub release base — the hall serves the same asset names under
# /release — and run it with sh exactly as a member's agent would,
# then again against a tampered tarball, where it must refuse and
# extract nothing. This is the execution pin the substring tests
# cannot be (#243 round 4: the round-3 blocker shipped because
# nothing ran the shell). The capture stops at any heading (`^#`,
# not `^## [0-9]`): step 1 carries a Windows subsection with a
# PowerShell block the lane's sh cannot run.
awk '/^## 1\./{on=1;next} /^#/{on=0} on && /^    /{sub(/^    /,""); print}' \
  docs/recipe.md > "$tmp/step1.sh"
grep -q "sha256sum" "$tmp/step1.sh" \
  || fail "step 1's block lost its checksum step: $(cat "$tmp/step1.sh")"
sed -i "s|https://github.com/mcdonc/inferguild/releases/latest/download|http://$addr/release|g" "$tmp/step1.sh"
rm -rf /tmp/inferguild-setup
sh "$tmp/step1.sh" || fail "the recipe's fetch step failed on a good set: $(cat "$tmp/step1.sh")"
test -x /tmp/inferguild-setup/guild \
  || fail "the recipe's fetch step extracted no binary"
cp "$rel/guild-linux-amd64.tar.gz" "$tmp/keep.tar.gz"
printf 'x' >> "$rel/guild-linux-amd64.tar.gz"
rm -rf /tmp/inferguild-setup
if sh "$tmp/step1.sh" >"$tmp/step1-tamper.out" 2>"$tmp/step1-tamper.err"; then
  fail "the recipe's fetch step accepted a tampered download"
fi
grep -q "checksum failed" "$tmp/step1-tamper.out" "$tmp/step1-tamper.err" \
  || fail "the tampered run did not name the checksum: $(cat "$tmp/step1-tamper.out" "$tmp/step1-tamper.err")"
test ! -e /tmp/inferguild-setup/guild \
  || fail "the tampered run extracted a binary"
cp "$tmp/keep.tar.gz" "$rel/guild-linux-amd64.tar.gz"
rm -rf /tmp/inferguild-setup

echo "release-lane: JOINING.md's own fetch block runs as written (pass and tamper)" >&2
# The doc's fence is the human text where round 4's blocker lived —
# extract the fence holding the checksum step, strip the attach
# (tested below on its own), substitute the hall, and run it: a
# good set extracts the binary; a tampered one extracts nothing
# and never reaches the then-branch's commands. First fence only:
# the Windows fence below it also mentions the sums file, and
# the lane's sh cannot run it.
awk '/^```/{if(f&&buf~/SHA256SUMS/&&!done){printf "%s",buf; done=1} f=!f; buf=""; next} f{buf=buf $0 "\n"}' \
  JOINING.md > "$tmp/joining-block.sh"
grep -q "sha256sum" "$tmp/joining-block.sh" \
  || fail "JOINING's block lost its checksum step"
sed -i -e "s|https://github.com/mcdonc/inferguild/releases/latest/download|http://$addr/release|g" \
  -e "/guild attach/,/--hall/d" "$tmp/joining-block.sh"
rm -rf /tmp/inferguild-setup
sh "$tmp/joining-block.sh" \
  || fail "JOINING's block failed on a good set: $(cat "$tmp/joining-block.sh")"
test -x /tmp/inferguild-setup/guild \
  || fail "JOINING's block extracted no binary"
printf 'x' >> "$rel/guild-linux-amd64.tar.gz"
rm -rf /tmp/inferguild-setup
mkdir -p /tmp/inferguild-setup
# A planted binary in the paste dir is the round-5 attack: a
# failed check refuses to overwrite it, and nothing may run it.
# The doc's block is paste-safe, not a script — its failure arm
# ends in the echo — so the exit code carries nothing; the
# properties are the message, the refusal, and the planted
# binary never running.
printf '#!/bin/sh\necho PLANTED-RAN "$@" > /tmp/inferguild-setup/planted\n' \
  > /tmp/inferguild-setup/guild
chmod +x /tmp/inferguild-setup/guild
sh "$tmp/joining-block.sh" >"$tmp/joining-out" 2>"$tmp/joining-err" || true
test ! -f /tmp/inferguild-setup/planted \
  || fail "JOINING's block ran the planted binary after a failed checksum"
grep -q "checksum failed" "$tmp/joining-out" "$tmp/joining-err" \
  || fail "the tampered run did not name the checksum"
grep -q "PLANTED-RAN" /tmp/inferguild-setup/planted 2>/dev/null \
  && fail "the planted binary ran"
cp "$tmp/keep.tar.gz" "$rel/guild-linux-amd64.tar.gz"
rm -rf /tmp/inferguild-setup

echo "release-lane: docs/getting-an-invite.md's fences run as written (#404)" >&2
# The first docs page shows the download now (#404): the served
# one-liner, and a checked fence beside it. Both are human text a
# member pastes. The lane runs each exactly as printed — the
# one-liner in a scratch dir (it unpacks into the cwd), the
# checked fence pass and tamper with a planted binary, the same
# paste-safety properties JOINING's block carries. The one-liner
# is also pinned char-for-char against the joined page's served
# line (#519 — 4811fbe moved the line off the front door), and
# the lane is the only thing that holds the docs copy to it.
awk '/^```/{if(f&&buf~/tar -xz guild/&&!done){printf "%s",buf; done=1} f=!f; buf=""; next} f{buf=buf $0 "\n"}' \
  docs/getting-an-invite.md > "$tmp/docs-oneliner"
grep -q "releases/latest/download/guild-" "$tmp/docs-oneliner" \
  || fail "the docs one-liner lost its fetch: $(cat "$tmp/docs-oneliner")"
sed "s|https://github.com/mcdonc/inferguild/releases/latest/download|http://$addr/release|g" "$tmp/docs-oneliner" \
  > "$tmp/docs-oneliner-run.sh"
dod="$tmp/docs-one-dir"; rm -rf "$dod"; mkdir -p "$dod"
( cd "$dod" && sh "$tmp/docs-oneliner-run.sh" ) \
  || fail "the docs one-liner failed on a good set: $(cat "$tmp/docs-oneliner")"
test -x "$dod/guild" \
  || fail "the docs one-liner extracted no binary"
# The fetch line rides the joined page now (#519): the lane runs
# the join itself — the founder's token drafts an invitation, the
# form POST answers with the outcome page, and the line is pulled
# from its <pre>. The template stamps the shell metacharacters
# with HTML entities, so the extraction unescapes them before the
# char-for-char diff against the docs one-liner.
demo_mtok=$("$tmp/guildhall" token issue --member demo --ledger "$tmp/ledger.db")
GUILD_TOKEN="$demo_mtok" "$tmp/daemon" invite draft \
  --to cy@example.com --name cy --reason "release-channel lane" \
  --hall "http://$addr" >"$tmp/invite.out" 2>"$tmp/invite.err" \
  || fail "the founder's draft refused: $(cat "$tmp/invite.err")"
code=$(grep -o 'inv_[A-Z2-9]\{10\}' "$tmp/invite.out" | head -1) \
  || fail "the minted invitation carried no code"
joined=$(curl -fsSL -H 'Accept: text/html' -X POST \
  "http://$addr/signup/$code" --data 'name=cy&agree=yes') \
  || fail "the signup POST refused: $joined"
sed 's/<[^>]*>//g' <<<"$joined" \
  | grep '^curl -fsSL' \
  | sed -e 's/&lt;/</g' -e 's/&gt;/>/g' -e "s/&#39;/'/g" \
        -e 's/&#34;/"/g' -e 's/&amp;/\&/g' \
  > "$tmp/served-oneliner" \
  || fail "the joined page serves no fetch line"
# The served line and the docs one-liner carry the same GitHub
# release base now (#596): the diff is direct, no substitution.
diff -u "$tmp/served-oneliner" "$tmp/docs-oneliner" \
  || fail "the docs one-liner and the served line drifted"

# First fence only: the Windows fence below also mentions the
# sums file, and the lane cannot run PowerShell.
awk '/^```/{if(f&&buf~/SHA256SUMS/&&!done){printf "%s",buf; done=1} f=!f; buf=""; next} f{buf=buf $0 "\n"}' \
  docs/getting-an-invite.md > "$tmp/docs-block.sh"
grep -q "sha256sum" "$tmp/docs-block.sh" \
  || fail "the docs fence lost its checksum step"
sed -i "s|https://github.com/mcdonc/inferguild/releases/latest/download|http://$addr/release|g" "$tmp/docs-block.sh"
dod2="$tmp/docs-block-dir"; rm -rf "$dod2"; mkdir -p "$dod2"
( cd "$dod2" && sh "$tmp/docs-block.sh" ) \
  || fail "the docs fence failed on a good set: $(cat "$tmp/docs-block.sh")"
test -x "$dod2/guild" \
  || fail "the docs fence extracted no binary"
printf 'x' >> "$rel/guild-linux-amd64.tar.gz"
rm -rf "$dod2"; mkdir -p "$dod2"
# The planted binary is the round-5 attack again, in the fence's
# own cwd: a failed check must leave it untouched and never run
# it. "Untouched" is asserted, not implied — an unconditional
# tar after a failed echo would overwrite the planted binary
# without running it, and an exit 1 (the agent recipe's script
# shape) would pass a run that never reaches the tar. The cmp
# catches the first, the grep the second; a sh run alone sees
# neither, because exit 1 halts the script before the unpack.
printf '#!/bin/sh\necho PLANTED-RAN "$@" > planted.out\n' > "$dod2/guild"
chmod +x "$dod2/guild"
cp "$dod2/guild" "$tmp/planted-ref"
( cd "$dod2" && sh "$tmp/docs-block.sh" ) >"$tmp/docs-out" 2>"$tmp/docs-err" || true
test ! -f "$dod2/planted.out" \
  || fail "the docs fence ran the planted binary after a failed checksum"
cmp -s "$dod2/guild" "$tmp/planted-ref" \
  || fail "the tampered docs fence extracted over the planted binary"
grep -q "checksum failed" "$tmp/docs-out" "$tmp/docs-err" \
  || fail "the tampered docs fence did not name the checksum"
grep -q "exit 1" "$tmp/docs-block.sh" \
  && fail "the docs fence uses exit 1 — it is paste text, not a script"
cp "$tmp/keep.tar.gz" "$rel/guild-linux-amd64.tar.gz"

echo "release-lane: the bare-machine fetch and the attach command (#242)" >&2
inst="$tmp/root"
mkdir -p "$inst/usr/local/bin"
curl -fsSL "http://$addr/release/guild-linux-amd64.tar.gz" \
  | tar -xz -C "$inst/usr/local/bin" guild
test -x "$inst/usr/local/bin/guild" || fail "the fetched binary did not land"
( cd "$dl" && sha256sum -c SHA256SUMS > /dev/null ) \
  || fail "the fetched set does not match the sums"
GUILD_TOKEN="$demo_mtok" "$inst/usr/local/bin/guild" attach \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b \
  --quant q4_k_m --context 32768 --params 32 \
  --state "$inst/var/lib/guild" \
  --hall "http://$addr" &> "$tmp/attach.log" \
  || fail "guild attach failed: $(cat "$tmp/attach.log")"
grep -q "this machine is n_" "$tmp/attach.log" \
  || fail "attach never named the identity: $(cat "$tmp/attach.log")"
test -f "$inst/var/lib/guild/node.json" \
  || fail "attach wrote no node.json"
jq -e '.url == "http://127.0.0.1:8000" and .models[0].id == "qwen3-32b" and .models[0].quant == "q4_k_m" and .models[0].context == 32768 and .models[0].params == 32' \
  "$inst/var/lib/guild/engine.json" > /dev/null \
  || fail "the written engine config is wrong: $(cat "$inst/var/lib/guild/engine.json")"

# The trust root rides the attach (#252): the hall's release route
# served guild-engine-signing.pub, attach checked it parses and
# pinned it — the state dir is the daemon's whole configuration, so
# the serve line carries no --engine and no --catalog-key.
grep -q "pinned the catalog trust root" "$tmp/attach.log" \
  || fail "attach never pinned the trust root: $(cat "$tmp/attach.log")"
cmp -s "$inst/var/lib/guild/catalog.pub" "$dl/guild-engine-signing.pub" \
  || fail "the pinned trust root is not the hall's key"
grep -q "guild serve --hall http://$addr --state $inst/var/lib/guild" "$tmp/attach.log" \
  || fail "the serve line lost its shape: $(cat "$tmp/attach.log")"

echo "release-lane: a model without its serving facts is refused (#147)" >&2
if GUILD_TOKEN="$demo_mtok" "$inst/usr/local/bin/guild" attach \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b \
  --state "$tmp/nofacts-state" --engine "$tmp/nofacts-engine.json" \
  --hall "http://$addr" &> "$tmp/nofacts.log"; then
  fail "attach accepted an id-only model"
fi
grep -q "quant" "$tmp/nofacts.log" \
  || fail "the refusal does not name the facts floor: $(cat "$tmp/nofacts.log")"

echo "release-lane: no --engine-url is refused — attach-only (#110)" >&2
if GUILD_TOKEN="$demo_mtok" "$inst/usr/local/bin/guild" attach \
  --model qwen3-32b \
  --state "$tmp/nourl-state" --engine "$tmp/nourl-engine.json" \
  --hall "http://$addr" &> "$tmp/nourl.log"; then
  fail "attach ran without an engine URL"
fi
grep -q "engine" "$tmp/nourl.log" \
  || fail "the refusal does not name the engine rule: $(cat "$tmp/nourl.log")"

echo "release-lane: the installed daemon dials — the attach-written state, run directly" >&2
# The bare serve line (#252): no --engine, no --catalog-key — the
# state dir attach wrote is the daemon's whole configuration.
( cd "$inst" && GUILD_INSTALL_ROOT="$inst" "$inst/usr/local/bin/guild" serve \
  --hall "http://$addr" \
  --state "$inst/var/lib/guild" ) &> "$tmp/guild.log" &
bd=$!
ok=""
for _ in $(seq 1 200); do
  grep -q "guildhall connected" "$tmp/guild.log" && ok=1 && break
  sleep 0.1
done
[ -n "$ok" ] || fail "the attached daemon never authenticated: $(cat "$tmp/guild.log")"

echo "release-lane: fetch, verify, attach, serve, dial — the release channel works end to end" >&2
