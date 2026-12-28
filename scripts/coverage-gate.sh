#!/usr/bin/env bash
# coverage-gate — the 100% invariant (issue #438). The suite runs
# with -coverpkg=./..., so a statement another package's test
# exercises counts as covered (the ledger's SQLite tests cover the
# sqlc queries that way). The merged profile is checked against
# scripts/coverage-exclusions.txt, and any uncovered statement
# outside the list fails the gate.
#
# The exclusions hold main() bodies only: each ends in os.Exit or
# an accept loop no test survives. The list refuses entries the
# tree no longer holds, so it cannot drift.
#
# Go's cover tool measures statements per block. A block is the
# body of an if, a case, a loop, or a plain sequence, so "every
# block executes" forces both sides of every branch. That is the
# closest Go gets to branch coverage, and this gate enforces it.
set -euo pipefail
if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "coverage-gate: run inside the devenv shell — the Go toolchain is nix-provisioned (devenv shell -- coverage-gate)" >&2
  exit 127
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

profile="$(mktemp)"
funcmap="$(mktemp)"
trap 'rm -f "$profile" "$funcmap"' EXIT

go test ./... -count=1 -coverpkg=./... -coverprofile="$profile"
go tool cover -func="$profile" >"$funcmap" 2>/dev/null

python3 scripts/coverage_gate.py \
  --profile "$profile" \
  --funcmap "$funcmap" \
  --exclusions scripts/coverage-exclusions.txt
