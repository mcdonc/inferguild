#!/usr/bin/env bash
# build — go build ./..., the compilation check (CI runs it as
# `devenv shell -- build`). Works from any directory. Requires the
# devenv shell: the Go toolchain is nix-provisioned, and a host go
# without its C compiler fails mid-build.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "build: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- build)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
if [ -f go.mod ]; then
  go build ./...
else
  echo "build: no go.mod at the repo root; nothing to build" >&2
fi
