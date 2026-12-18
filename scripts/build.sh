#!/usr/bin/env bash
# build — go build ./..., the compilation check (CI runs it as
# `devenv shell -- build`). Works from any directory. Outside the
# devenv shell the Go toolchain is missing — by design, the
# toolchain is nix-provisioned.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
if [ -f go.mod ]; then
  go build ./...
else
  echo "build: no go.mod at the repo root; nothing to build"
fi
