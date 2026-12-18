#!/usr/bin/env bash
# fmt — gofmt -l -w over the repo's Go sources. Works from any
# directory. Outside the devenv shell gofmt is missing — by design,
# the toolchain is nix-provisioned.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
# Prune (don't filter) trees we must never touch: .devenv, .git,
# and .worktrees — in-flight worktrees hold other branches' files
# and gofmt -w would rewrite them (review finding #1).
mapfile -t go_files < <(find . \
  \( -name .devenv -o -name .git -o -name .worktrees \) -prune \
  -o -name '*.go' -print)
if [ ${#go_files[@]} -gt 0 ]; then
  gofmt -l -w "${go_files[@]}"
else
  echo "fmt: no .go files found; nothing to format"
fi
