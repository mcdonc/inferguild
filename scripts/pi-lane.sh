#!/usr/bin/env bash
# pi lane — the pi extension's contract test (#188, #376). The
# extension is TypeScript that an external product loads, so the
# lane installs a pinned pi from npm into a scratch dir, points
# the smoke harness at it, and the harness loads the extension
# through pi's own jiti loader and drives it through the real
# compat Models runtime against a stub hall: keyless registration
# with the /login door, login storing the credential, wrong-key
# and abort and unreachable-hall failures, the ambient fallbacks,
# the catalog snapshot's offline semantics, and one end-to-end
# chat request proving the stored key reaches the wire. Run:
# pi-lane in the devenv shell — node and npm are nix-provisioned
# and exist only there. PI_TEST_ROOT overrides the install for
# local experiments (a locally built pi, another version); CI
# always uses the pin, and a bump here is deliberate — a newer pi
# must pass this lane before the pin moves.
set -euo pipefail
LANE_TOOLCHAIN_NOTE="node and npm are nix-provisioned"
source "$(dirname "$0")/lib.sh"
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
scratch_dir

# The pin: the extension targets this pi's extension API.
pi_pin=1.10.0

if [ -n "${PI_TEST_ROOT:-}" ]; then
  [ -d "$PI_TEST_ROOT" ] ||
    fail "PI_TEST_ROOT=$PI_TEST_ROOT is not a directory"
else
  echo "pi-lane: installing @earendil-works/pi-coding-agent@$pi_pin"
  npm install --prefix "$tmp/pi-pin" --no-audit --no-fund \
    --loglevel=error "@earendil-works/pi-coding-agent@$pi_pin" >/dev/null ||
    fail "npm install of pi@$pi_pin failed"
  PI_TEST_ROOT="$tmp/pi-pin/node_modules/@earendil-works/pi-coding-agent"
fi

PI_TEST_ROOT="$PI_TEST_ROOT" node "$root/pi/test/smoke.mjs" ||
  fail "the smoke harness failed"
echo "pi-lane: OK"
