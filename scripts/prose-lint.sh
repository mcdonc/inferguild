#!/usr/bin/env bash
# prose-lint — the AGENTS.md docs-prose rules a script can check
# (issue #204). Three checks, all on the banned verbs:
#
#   ride   "ride" in every form — banned outright (AGENTS.md, #872).
#          Matches ride, rides, riding, ridden, rode, and the
#          double-r spelling in code too (riden). "bridge" and
#          "rider" do not match.
#   dial   "dial" in every form — banned outright (AGENTS.md, #872).
#          Matches dial, dials, dialed, dialing, dialled, dialling,
#          dialer, and hyphenated forms like dial-out. "diamond" and
#          "dialect" do not match.
#   names  "names" (or "name"), and the inflected "named", as a
#          path-verb: a form of "to name" followed by an article and
#          then a path-ish noun — file, path, directory, binding,
#          location (singular or plural). Up to two words may sit
#          between the article and the noun (adjectives: "names a
#          write-capable file API"). Ordinary uses do not match:
#          "names and values" has no article, "the function names its
#          parameters" has "its", and a noun that is the subject of a
#          relative clause is not the verb — a verb or pronoun right
#          after the path noun ("the display name the invitation
#          carries", "the cache name the file uses") rules the match
#          out. The check is case-sensitive on purpose: the tell is
#          the mid-sentence verb, and a sentence-leading imperative
#          ("Name the file you want") is an instruction, not the tell.
#          Known, accepted limits: a three-word gap is not matched
#          ("names the config and state file"), and a possessive inside
#          the gap ("names the guildhall's config file") is not matched.
#          The check also cannot tell a path-verb from a noun that
#          heads a relative clause when the two are structurally
#          identical ("names the file it hashes" vs "the name the file
#          uses"): it drops the noun reading only when the article is
#          "the" and a verb or pronoun follows the path noun, which
#          catches the common FP shape ("the name the file uses") but
#          also drops verb-shaped sentences of that shape. The bias is
#          toward the clean side: a missed tell is a docs nit, a false
#          positive blocks a commit.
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

RIDE_RE='\b(ride|rides|riding|ridden|rode|riden)\b'
DIAL_RE='\bdial(s|ed|ing|led|ler)?\b'
# \b is a GNU grep extension; this script runs on GNU grep only (nixpkgs
# and ubuntu-latest both provide it). On a BSD grep the pattern errors
# and check() fails closed with a tool-error message, so the lint never
# passes silently on an unsupported grep.
#
# The names match is a candidate, not a verdict: names_is_relative()
# below drops the ones where the word right after the path noun is a
# verb or pronoun, because that shape is a noun acting as the subject of
# a relative clause ("the cache name the file uses"), not the path-verb
# tell. An adjective or a sentence end leaves the noun the object of
# "name" (the tell), so it survives. The drop list errs toward the
# clean side: a word it wrongly drops can only be a rare real tell that
# stays unflagged.
NAMES_RE='\bnam(e[sd]?|ing)\s+(a|the|an)\s+([A-Za-z-]+[[:space:]]+){0,2}(files?|paths?|directories?|bindings?|locations?)\b'
# Words that, sitting right after the path noun in a names candidate,
# mark a relative clause ("name the file USES" — the noun is the
# subject of a clause) rather than the path-verb tell. A pronoun or
# verb there means the word before it ("name") is a noun; an adjective
# or a sentence end leaves it the object of "name" (the verb tell). The
# list errs toward the clean side: a word it wrongly drops can only be
# a rare real tell that stays unflagged.
NAMES_AFTER_NOUN_RE='^(that|this|these|those|it|its|which|who|whom|whose|is|are|was|were|be|been|being|use|uses|used|carry|carries|carried|hold|holds|held|map|maps|mapped|refer|refers|referred|point|points)$'

# in_scope reports whether a repo-relative path is linted at all.
in_scope() {
  [[ "$1" =~ ^docs/.*\.md$ ]] || [[ "$1" =~ (^|/)README\.md$ ]]
}

# scope_files lists every in-scope file. In a git tree, tracked files
# only (.worktrees is untracked and excluded); untracked files are the
# author's to stage, and the hook lints staged files directly. Outside
# a git tree, a pruned find takes over.
scope_files() {
  local rc=0
  if git rev-parse --git-dir >/dev/null 2>&1; then
    git ls-files | grep -E '^docs/.*\.md$|(^|/)README\.md$' || rc=$?
    # Fail closed on a listing tool error, the same way check() does:
    # a broken grep here would otherwise degrade to "no in-scope files"
    # and the lint would pass on an empty set.
    if [ $rc -gt 1 ]; then
      echo "prose-lint: git ls-files listing failed (grep rc=$rc)" >&2
      return 1
    fi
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
  local kept=0
  while IFS= read -r line; do
    # names candidates get a relative-clause post-filter: a match
    # whose article is "the" and whose path noun is followed by a verb
    # or pronoun ("the cache name the file uses") is a noun, not the
    # path-verb tell, and is dropped.
    if [ "$label" = "names" ] && names_is_relative "$file" "${line%%:*}"; then
      continue
    fi
    printf '%s\n' "$line"
    kept=$((kept + 1))
  done <<< "$out"
  # Return 1 only when at least one real hit survived the filter.
  [ $kept -gt 0 ] && return 1
  return 0
}

# names_is_relative reports whether the names candidate on line N of
# the file is a noun followed by a relative clause rather than the
# path-verb tell. The candidate shape is "...name[s|d|ing] <article>
# <gap...> <path-noun> <word>...". The rule: if the article is "the"
# AND the word right after the path noun is in NAMES_AFTER_NOUN_RE (a
# pronoun or verb), the noun is the subject of a relative clause ("the
# cache name the file uses"), and the candidate is dropped. Every
# other shape — "a"/"an", an adjective gap, or a non-verb word after
# the noun — leaves "name" as the verb (the tell), so the candidate
# survives. The "the"-only restriction is deliberate: a relative clause
# needs the definite article, and the verb tell overwhelmingly uses
# "a"/"an" or an adjective, so the rule catches the FP shape ("the
# cache name the file uses") while keeping the TP shape ("names the
# file it hashes", "named the file it wrote"). Pure bash word splitting
# — no awk, whose ERE dialect (interval expressions, \b) differs across
# implementations and would make this fragile.
names_is_relative() {
  local file="$1" lineno="$2" src words i w art j noun_idx word
  src=$(sed -n "${lineno}p" "$file")
  read -ra words <<< "$src"
  # Find the first "name-verb article" pair, walk the gap (0-2 words)
  # to the first path noun, then read the word after it.
  for ((i = 0; i < ${#words[@]} - 1; i++)); do
    w="${words[$i]}"
    case "$w" in
      name|names|named|naming) ;;
      *) continue ;;
    esac
    art="${words[$((i + 1))]}"
    case "$art" in
      a|an|the) ;;
      *) continue ;;
    esac
    noun_idx=-1
    for ((j = i + 2; j < ${#words[@]}; j++)); do
      case "${words[$j]}" in
        file|files|path|paths|directory|directories|binding|bindings|location|locations)
          noun_idx=$j
          break
          ;;
      esac
    done
    [ $noun_idx -ge 0 ] || continue
    word="${words[$((noun_idx + 1))]:-}"
    # Only "the" + a pronoun/verb after the path noun is the
    # relative-clause shape; everything else is the verb tell.
    if [ "$art" = "the" ] && [ -n "$word" ] && printf '%s' "$word" | grep -qxE "$NAMES_AFTER_NOUN_RE"; then
      return 0
    fi
    return 1
  done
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
# case rules: ride and dial case-insensitive, names case-sensitive and
# with the relative-clause post-filter applied.
has_hit() {
  grep -qiE "$RIDE_RE|$DIAL_RE" "$1" && return 0
  local out line rc=0
  out=$(grep -nE "$NAMES_RE" "$1") || rc=$?
  [ $rc -gt 1 ] && return 2
  [ -z "$out" ] && return 1
  while IFS= read -r line; do
    names_is_relative "$1" "${line%%:*}" || return 0
  done <<< "$out"
  return 1
}

# self_test exercises the patterns on fixtures: every BAD file must
# draw a hit, every GOOD file must stay clean.
self_test() {
  local tmp fail=0
  tmp=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" RETURN

  cat > "$tmp/bad-names.md" <<'EOF'
The entry names a file it hashes, and names a directory too.
EOF
  cat > "$tmp/bad-names-gap.md" <<'EOF'
A source-discipline test fails the build if a content-handling
package names a write-capable file API.
EOF
  cat > "$tmp/bad-names-a.md" <<'EOF'
The daemon names a config file at boot.
EOF
  cat > "$tmp/bad-names-plural.md" <<'EOF'
The config names the paths directly.
EOF
  cat > "$tmp/bad-names-inflected.md" <<'EOF'
The test named a file it wrote, and is naming a directory now.
EOF
  cat > "$tmp/bad-ride.md" <<'EOF'
The token rides the same assertions, and the browser leg rides curl.
The proxy rode the stream through; a riden entry never lands.
EOF
  cat > "$tmp/bad-dial.md" <<'EOF'
The daemon always dials out; the dialer keeps a dial-out fallback,
and the dial loop starts over on a deny. Dialed once is enough.
The British spelling is dialling, and it is banned the same.
EOF
  cat > "$tmp/good-ordinary.md" <<'EOF'
The field names and values travel together.
The function names its parameters after the caller names them.
EOF
  cat > "$tmp/good-relative.md" <<'EOF'
The invitee is the display name the invitation carries.
The cache name the file uses is the key, not the value.
EOF
  cat > "$tmp/good-lookalikes.md" <<'EOF'
The bride wore white beside the diamond cutter, and no dialect
of the story uses the word. The bridge and the rider are fine too.
EOF
  cat > "$tmp/good-imperative.md" <<'EOF'
Name the file you want and point the config at it.
EOF

  local bad good
  for bad in bad-names bad-names-gap bad-names-a bad-names-plural bad-names-inflected bad-ride bad-dial; do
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

# Resolve a path argument to a repo-relative, existing file. The hook
# (prek) passes absolute paths; a manual run may pass paths relative to
# the caller's cwd, which is not the repo root. Absolute paths are used
# as-is; relative ones are tried against the repo root and against the
# caller's cwd. in_scope only ever sees the repo-relative form.
resolve_arg() {
  local a="$1" r
  if [ -f "$a" ]; then
    r="$(realpath --relative-to="$root" "$a" 2>/dev/null)" || r="$a"
    printf '%s' "$r"
    return 0
  fi
  if [ -f "$root/$a" ]; then
    printf '%s' "$a"
    return 0
  fi
  return 1
}

files=()
if [ "$#" -gt 0 ]; then
  for f in "$@"; do
    rel=$(resolve_arg "$f") || continue
    in_scope "$rel" && files+=("$rel")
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
  # A missing file (manual runs; prek itself never passes one — it
  # skips staged deletions) is not a lint violation: skip it quietly.
  [ -f "$f" ] || continue
  scan_file "$f" || rc=1
done
if [ $rc -ne 0 ]; then
  echo >&2
  echo "prose-lint: banned-verb tells above (AGENTS.md docs-prose rules; #204)" >&2
fi
exit $rc