#!/usr/bin/env bash
# prose-lint — the AGENTS.md docs-prose rules a script can check
# (issue #204). Three checks, all on the banned verbs:
#
#   ride   "ride" in every form — banned outright (AGENTS.md, #872).
#   dial   "dial" in every form — banned outright (AGENTS.md, #872).
#          Matches dial, dials, dialed, dialing, dialled, dialer, and
#          hyphenated forms like dial-out. "diamond" and "dialect"
#          do not match.
#   names  "names" (or "name") as a path-verb: an article followed by
#          up to two words and then a path-ish noun — file, path,
#          directory, binding, location (singular or plural).
#          Ordinary uses do not match: "names and values" has no
#          article, "the function names its parameters" has "its",
#          "the display name the invitation carries" ends in a
#          non-path noun. The check is case-sensitive on purpose:
#          the tell is the mid-sentence verb, and a sentence-leading
#          imperative ("Name the file you want") is an instruction,
#          not the tell.
#
# Scope: markdown under docs/ and every README.md in the tree.
# AGENTS.md is out of scope by construction — it is the rules
# document and must carry the banned words as examples. Code
# comments and docstrings are out of scope too (AGENTS.md exempts
# them); only the markdown above is scanned. Inline-code spans are
# not exempt: a flag or path named with a banned verb inside
# backticks is still prose the lint should see.
#
# Usage:
#   scripts/prose-lint.sh              # every in-scope file in the repo
#   scripts/prose-lint.sh FILES...     # only the given in-scope files
#                                      # (the pre-commit hook's mode;
#                                      # out-of-scope files are skipped)
#   scripts/prose-lint.sh --self-test  # fixture check of the patterns
#
# No DEVENV_ROOT guard: the script needs only bash and grep, not the
# nix-provisioned toolchain, so CI runs it straight from a checkout.
set -euo pipefail

RIDE_RE='\b(ride|rides|riding|ridden)\b'
DIAL_RE='\bdial(s|ed|ing|led|ler)?\b'
NAMES_RE='\bname[s]?\s+(a|the|an)\s+([A-Za-z-]+[[:space:]]+){0,2}(files?|paths?|directories?|bindings?|locations?)\b'

# in_scope reports whether a repo-relative path is linted at all.
in_scope() {
  [[ "$1" =~ ^docs/.*\.md$ ]] || [[ "$1" =~ (^|/)README\.md$ ]]
}

# scope_files lists every in-scope file. In a git tree, tracked files
# only (.worktrees is untracked and excluded). Outside a git tree, a
# pruned find takes over.
scope_files() {
  if git rev-parse --git-dir >/dev/null 2>&1; then
    git ls-files | grep -E '^docs/.*\.md$|(^|/)README\.md$' || true
  else
    find . \( -name .git -o -name .worktrees -o -name .devenv -o -name node_modules \) -prune -o \
      -type f \( -path './docs/*.md' -o -name 'README.md' \) -print | sed 's|^\./||'
  fi
}

# check prints every banned-verb hit in a file, one line per hit:
# file:lineno: [label] matched text. Returns 1 when the file has any
# hit, 0 when it is clean. Fails closed on a tool error (grep rc=2),
# the same way the gocyclo hook does: a lint that silently passes on
# an unreadable file is not a gate.
check() {
  local label="$1" re="$2" file="$3" out line rc=0
  # The names check is case-sensitive; ride and dial are not.
  local opts="-n"
  [ "$label" = "names" ] || opts="-ni"
  out=$(grep $opts -E "$re" "$file") || rc=$?
  if [ $rc -gt 1 ]; then
    echo "prose-lint: grep failed (rc=$rc) on $file" >&2
    return 1
  fi
  [ -z "$out" ] && return 0
  while IFS= read -r line; do
    printf '%s:%s: [%s] %s\n' "$file" "${line%%:*}" "$label" "${line#*:}"
  done <<< "$out"
  return 1
}

# scan_file runs all three checks over one file. Returns 1 on any hit.
scan_file() {
  local f="$1" rc=0
  check "ride"  "$RIDE_RE"  "$f" || rc=1
  check "dial"  "$DIAL_RE"  "$f" || rc=1
  check "names" "$NAMES_RE" "$f" || rc=1
  return $rc
}

# has_hit is the self-test's boolean view of scan_file, with the same
# case rules: ride and dial case-insensitive, names case-sensitive.
has_hit() {
  grep -qiE "$RIDE_RE|$DIAL_RE" "$1" && return 0
  grep -qE "$NAMES_RE" "$1"
}

# self_test exercises the patterns on fixtures: every BAD file must
# draw a hit, every GOOD file must stay clean.
self_test() {
  local tmp fail=0
  tmp=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" RETURN

  cat > "$tmp/bad-names.md" <<'EOF'
The entry names the file it hashes, and names the directory too.
EOF
  cat > "$tmp/bad-names-gap.md" <<'EOF'
A source-discipline test fails the build if a content-handling
package names a write-capable file API.
EOF
  cat > "$tmp/bad-names-plural.md" <<'EOF'
The config names the paths directly.
EOF
  cat > "$tmp/bad-ride.md" <<'EOF'
The token rides the same assertions, and the browser leg rides curl.
EOF
  cat > "$tmp/bad-dial.md" <<'EOF'
The daemon always dials out; the dialer keeps a dial-out fallback,
and the dial loop starts over on a deny. Dialed once is enough.
EOF
  cat > "$tmp/good-ordinary.md" <<'EOF'
The field names and values travel together.
The function names its parameters after the caller names them.
EOF
  cat > "$tmp/good-relative.md" <<'EOF'
The invitee is the display name the invitation carries.
EOF
  cat > "$tmp/good-lookalikes.md" <<'EOF'
The bride wore white beside the diamond cutter, and no dialect
of the story uses the word.
EOF
  cat > "$tmp/good-imperative.md" <<'EOF'
Name the file you want and point the config at it.
EOF

  local bad good
  for bad in bad-names bad-names-gap bad-names-plural bad-ride bad-dial; do
    if has_hit "$tmp/$bad.md"; then
      echo "self-test: ok — $bad.md flagged"
    else
      echo "self-test: FAIL — $bad.md should be flagged" >&2
      fail=1
    fi
  done
  for good in good-ordinary good-relative good-lookalikes good-imperative; do
    if has_hit "$tmp/$good.md"; then
      echo "self-test: FAIL — $good.md should stay clean" >&2
      fail=1
    else
      echo "self-test: ok — $good.md clean"
    fi
  done
  if [ $fail -eq 0 ]; then
    echo "self-test: all fixtures behaved"
  fi
  return $fail
}

if [ "${1:-}" = "--self-test" ]; then
  self_test
  exit $?
fi

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

files=()
if [ "$#" -gt 0 ]; then
  for f in "$@"; do
    in_scope "$f" && files+=("$f")
  done
else
  while IFS= read -r f; do
    files+=("$f")
  done < <(scope_files)
fi

if [ ${#files[@]} -eq 0 ]; then
  echo "prose-lint: no in-scope files"
  exit 0
fi

rc=0
for f in "${files[@]}"; do
  scan_file "$f" || rc=1
done
if [ $rc -ne 0 ]; then
  echo >&2
  echo "prose-lint: banned-verb tells above (AGENTS.md docs-prose rules; #204)" >&2
fi
exit $rc