#!/usr/bin/env bash
# lib.sh — the helpers the lane scripts share. Sourced by
# scripts/*-lane.sh, never run on its own. It holds the
# devenv-shell check, the scratch directory and its teardown, the
# binary builds, fail, and code_of.
#
# The lane name comes from the sourcing script's $0, so the
# messages read the same as the per-script copies they replace. A
# lane whose toolchain is not the Go one sets LANE_TOOLCHAIN_NOTE
# before sourcing (pi-lane: node and npm).

lane=$(basename "$0")
lane=${lane%.sh}

if [ -z "${DEVENV_ROOT:-}" ]; then
  echo "$lane: run inside the devenv shell — ${LANE_TOOLCHAIN_NOTE:-the Go toolchain is nix-provisioned} (devenv shell -- $lane)" >&2
  exit 127
fi

# scratch_dir — create the lane's scratch directory ($tmp) and set
# the exit trap. The trap runs cleanup, which kills the lane's
# background processes and removes $tmp.
scratch_dir() {
  tmp=$(mktemp -d)
  trap cleanup EXIT
}

# build_binaries <name>... — go build each named binary into $tmp.
# The name maps to the package it builds from: guildhall, guild,
# daemon (the guild package, under the name the daemon ships by),
# mockengine, smtpsink, ledgercheck.
build_binaries() {
  local name pkg
  for name in "$@"; do
    case "$name" in
      guildhall) pkg=./guildhall ;;
      guild|daemon) pkg=./guild ;;
      mockengine) pkg=./dev/mockengine ;;
      smtpsink) pkg=./dev/smtpsink ;;
      ledgercheck) pkg=./dev/ledgercheck ;;
      *) echo "$lane: build_binaries: unknown binary $name" >&2; exit 1 ;;
    esac
    go build -o "$tmp/$name" "$pkg"
  done
}

# cleanup — kill the background processes the lane started and
# remove the scratch directory. Each lane sets only some of the
# PID variables; the unset ones are skipped.
cleanup() {
  kill "${me:-}" "${me2:-}" "${gh:-}" "${gh2:-}" "${bd:-}" "${bd2:-}" \
    "${bda:-}" "${bdb:-}" "${sink:-}" "${traffic:-}" "${inviter:-}" \
    2>/dev/null || true
  if [ -n "${tmp:-}" ]; then
    rm -rf "$tmp" || true
  fi
}

fail() { echo "$lane: FAIL: $*" >&2; exit 1; }

# code_of — the HTTP status code of a curl request, body dropped.
code_of() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
