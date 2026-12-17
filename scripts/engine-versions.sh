#!/usr/bin/env bash
# engine-versions.sh — regenerate engines/version.json, the engine
# version map (issue #19): backend → llama.cpp build number at the
# pinned rev + the derivation hash of its archive. The map is what
# the catalog item floors models against (engine_build_min, PROTOCOL
# §4) and what hello.daemon.engine's build number refers to; the
# derivation hash anchors the claim to bytes we can reproduce.
#
# Usage:
#   scripts/engine-versions.sh            # print to stdout
#   scripts/engine-versions.sh --write    # write engines/version.json
#
# Everything derives from nix/engines.nix — the one place the pin
# lives. This script never records a rev by hand: if engines.nix and
# the committed map disagree, CI's freshness check fails until the
# map is regenerated (this script, or the lane).
set -euo pipefail

die() { echo "engine-versions: $*" >&2; exit 1; }

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

write=0
[ "${1:-}" = "--write" ] && write=1
[ $# -le 1 ] || die "usage: $0 [--write]"

# The pin, straight from the one place it lives.
pin_json=$(nix eval --json .#pin --accept-flake-config 2>/dev/null) \
  || die "nix eval .#pin failed (run inside the flake checkout)"
tag=$(jq -r .tag <<<"$pin_json")
commit=$(jq -r .commit <<<"$pin_json")
build=$(jq -r .buildNumber <<<"$pin_json")

# One entry per backend: the archive derivation's hash. The .drv path
# of a derivation is input-addressed — identical inputs, identical
# hash — so the map stays stable until the pin (or nixpkgs, or the
# archive builder) actually moves. A command substitution cannot
# propagate die() out of drv_hash, so every hash is validated after
# the fact.
drv_hash() { # system backend
  local drv
  drv=$(nix eval --raw ".#packages.$1.archive-$2.drvPath" --accept-flake-config 2>/dev/null || true)
  # /nix/store/<32>-name.drv → the hash alone
  drv=$(basename "$drv")
  echo "${drv%%-*}"
}

check() { # name hash
  [ ${#2} -eq 32 ] || die "no derivation hash for $1 — nix eval failed (unfree? lock?)"
}

cpu=$(drv_hash x86_64-linux cpu); check cpu "$cpu"
vulkan=$(drv_hash x86_64-linux vulkan); check vulkan "$vulkan"
cuda12=$(drv_hash x86_64-linux cuda12); check cuda12 "$cuda12"
metal=$(drv_hash aarch64-darwin metal); check metal "$metal"

jq -n \
  --arg tag "$tag" --arg commit "$commit" --argjson build "$build" \
  --arg cpu "$cpu" \
  --arg vulkan "$vulkan" \
  --arg cuda12 "$cuda12" \
  --arg metal "$metal" \
  '{
     schema: 1,
     llama_cpp: {tag: $tag, commit: $commit, build: $build},
     backends: {
       cpu:    {system: "x86_64-linux",   build: $build, archive_drv: $cpu},
       vulkan: {system: "x86_64-linux",   build: $build, archive_drv: $vulkan},
       cuda12: {system: "x86_64-linux",   build: $build, archive_drv: $cuda12},
       metal:  {system: "aarch64-darwin", build: $build, archive_drv: $metal}
     }
   }' > engines/version.json.new

if [ "$write" = 1 ]; then
  mv engines/version.json.new engines/version.json
  echo "engine-versions: wrote engines/version.json"
else
  cat engines/version.json.new
  rm engines/version.json.new
fi
