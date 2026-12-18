#!/usr/bin/env bash
# fmt — gofmt -l -w over the repo's Go sources. Works from any
# directory. Requires the devenv shell: a host gofmt is unpinned
# and may reformat with different rules than the repo's gate.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "fmt: run inside the devenv shell — gofmt is nix-provisioned (devenv shell -- fmt)" >&2
  exit 127
fi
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
  echo "fmt: no .go files found; nothing to format" >&2
fi
