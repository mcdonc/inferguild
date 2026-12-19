#!/usr/bin/env bash
# engine-sign.sh — sign the engine archives' checksums with the guild
# key (issue #19; DESIGN: "sha256sum + guild-key signature script").
#
# Usage:
#   scripts/engine-sign.sh <dir> [private-key.pem]
#
# <dir> holds the lane's *.tar.gz engine archives. The script writes
#   <dir>/SHA256SUMS      — sha256 hex + two spaces + filename, one
#                            line per archive, sorted (sha256sum -c
#                            compatible: a member can verify with
#                            `sha256sum -c SHA256SUMS` alone)
#   <dir>/SHA256SUMS.sig  — the guild key's ed25519 signature over
#                            SHA256SUMS (openssl pkeyutl -rawin)
#
# and then verifies that signature against the committed public key
# (keys/guild-engine-signing.pub) — a signature that does not verify
# fails the script, so a lane can never ship an unverifyable set.
#
# The key argument may be omitted when ENGINE_SIGNING_KEY is set: a
# path to a PEM, or the PEM itself (CI passes the secret's content;
# it is written to a private temp file and removed after).
#
# The same key will sign the catalog (the Book of Rates): one guild
# key, one trust root.
set -euo pipefail

die() { echo "engine-sign: $*" >&2; exit 1; }

dir=${1:-}
key_arg=${2:-}
[ -n "$dir" ] && [ -d "$dir" ] || die "usage: $0 <artifact-dir> [private-key.pem]"
# Absolute before any cd below changes the working directory.
root="$(cd "$(dirname "$0")/.." && pwd)"
# The trust root the set is verified against: the committed public
# half. ENGINE_SIGNING_PUB overrides it — the release lane (#54)
# mints its own scratch key and stages its own public half; CI never
# sets it (the secret and the committed pub are one pair).
pub=${ENGINE_SIGNING_PUB:-$root/keys/guild-engine-signing.pub}
[ -f "$pub" ] || die "no public key at $pub (run from the repo, or pass an repo checkout)"

# Resolve the private key: argument, or ENGINE_SIGNING_KEY as path or
# PEM content.
tmpkey=""
cleanup() { [ -z "$tmpkey" ] || rm -f "$tmpkey"; }
trap cleanup EXIT
key=""
if [ -n "$key_arg" ]; then
  key=$key_arg
elif [ -n "${ENGINE_SIGNING_KEY:-}" ]; then
  if [ -f "$ENGINE_SIGNING_KEY" ]; then
    key=$ENGINE_SIGNING_KEY
  else
    tmpkey=$(mktemp)
    printf '%s\n' "$ENGINE_SIGNING_KEY" > "$tmpkey"
    chmod 600 "$tmpkey"
    key=$tmpkey
  fi
fi
[ -n "$key" ] && [ -f "$key" ] || die "no private key: pass one, or set ENGINE_SIGNING_KEY (path or PEM)"

shopt -s nullglob
archives=("$dir"/*.tar.gz)
shopt -u nullglob
[ ${#archives[@]} -gt 0 ] || die "no *.tar.gz in $dir"

# The set's version facts are pinned beside the archives when staged:
# beadle.version (the engine map) and beadle.version (the beadle stamp)
# feed the manifest and every update check, so they sign with the
# set. Missing is fine (a bare-archive signing still works).
extras=()
for f in beadle.version beadle.version; do
	[ -f "$dir/$f" ] && extras+=("$f")
done

cd "$dir"
rm -f SHA256SUMS SHA256SUMS.sig
sha256sum -- *.tar.gz "${extras[@]}" | sort -k2 > SHA256SUMS

openssl pkeyutl -sign -inkey "$key" -rawin -in SHA256SUMS -out SHA256SUMS.sig \
  || die "signing failed (is the key an ed25519 PEM?)"

openssl pkeyutl -verify -pubin -inkey "$pub" -rawin -in SHA256SUMS \
  -sigfile SHA256SUMS.sig \
  || die "signature does not verify against the committed public key"

count=${#archives[@]}
[ ${#extras[@]} -gt 0 ] && count=$((count + ${#extras[@]}))
echo "engine-sign: signed $count file(s) in $dir; signature verified against $pub"
