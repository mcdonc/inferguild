#!/usr/bin/env bash
# prose-lint — the AGENTS.md docs-prose rules a script can check
# (issue #204). Three checks, all on the banned verbs:
#
#   ride   "ride" in every form — banned outright (AGENTS.md, #872).
#          Matches ride, rides, riding, ridden, rode, and the
#          single-r misspelling riden. "bridge" and "rider" do not
#          match.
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
#          parameters" has "its", and a noun that heads a relative
#          clause is not the verb. The relative-clause test is a
#          finite-verb lookahead gated on the definite article: the
#          article is "the" AND the word after the path noun is a
#          pronoun ("it", "that") or one of a small set of common
#          verbs ("uses", "carries", ...) AND a further word follows —
#          the verb of the clause ("the cache name the file uses is
#          the key", "the display name the invitation carries"). The
#          "the"-only gate is deliberate: a relative clause needs the
#          definite article, so "names a file that/it + verb" is always
#          the tell (the object carries the clause) and survives. A
#          pronoun or verb at the end of the sentence, a non-verb word
#          after the noun, or an "a"/"an" article all leave the noun
#          the object of "name" (the tell), so it survives. Sentence
#          punctuation is stripped from each token before matching, so
#          "names a file." matches like "names a file" and "the file
#          uses." reaches the relative-word set. Every candidate on a
#          line is judged on its own, so a relative-clause candidate
#          never masks a real tell later on the same line. The check is
#          case-sensitive on purpose: the tell is the mid-sentence
#          verb, and a sentence-leading imperative ("Name the file you
#          want") is an instruction, not the tell. Known, accepted
#          limits: a three-word gap is not matched ("names the config
#          and state file"), and a possessive inside the gap ("names
#          the guildhall's config file") is not matched. A relative
#          clause whose verb is outside the small set ("the name the
#          file references") is not dropped and reads as a tell — the
#          bias is toward flagging: a false positive blocks a commit,
#          a missed tell is a docs nit.
#
# Scope: markdown under docs/, every README.md in the tree, and
# the root-level .md chapters (the six that moved out of docs/ in
# #374 — the pattern is "any root .md", so a chapter added later is
# covered without an edit here).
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
DIAL_RE='\bdial(l|ler|ling)?(s|ed|ing|led|er)?\b'
# \b is a GNU grep extension; this script runs on GNU grep only (nixpkgs
# and ubuntu-latest both provide it). On a BSD grep the pattern errors
# and check() fails closed with a tool-error message, so the lint never
# passes silently on an unsupported grep.
#
# The names match is a candidate, not a verdict: names_candidates()
# below scans every name+article+path-noun candidate on a line and
# drops the ones whose path noun is followed by a pronoun or a common
# verb plus one more word — the finite-verb shape of a relative clause
# ("the cache name the file uses is the key"). Everything else survives
# as a tell. The bias is toward flagging: a false positive blocks a
# commit, a missed tell is a docs nit.
NAMES_RE='\bnam(e[sd]?|ing)\s+(a|the|an)\s+([A-Za-z-]+[[:space:]]+){0,2}(files?|paths?|directories?|bindings?|locations?)\b'
# Pronouns and common verbs that, right after the path noun and with a
# further word behind them, mark a relative clause ("name the file
# USES", "name the file IT hashes") rather than the path-verb tell. The
# set is deliberately small and common: a relative verb outside it
# ("the name the file references") is not dropped and reads as a tell,
# which is the safe direction.
NAMES_REL_WORDS='^(that|this|these|those|it|its|which|who|whom|whose|is|are|was|were|be|been|being|use|uses|used|carry|carries|carried|hold|holds|held|map|maps|mapped|refer|refers|referred|point|points)$'

# in_scope reports whether a repo-relative path is linted at all.
in_scope() {
  [[ "$1" =~ ^docs/.*\.md$ ]] && return 0
  [[ "$1" =~ (^|/)README\.md$ ]] && return 0
  # The root-level chapters (#374): any root .md, AGENTS.md except —
  # the rules document carries the banned words as examples.
  [[ "$1" =~ ^[^/]+\.md$ && "$1" != "AGENTS.md" ]] && return 0
  return 1
}

# scope_files lists every candidate markdown file; the main loop
# filters the listing through in_scope, the single source of truth
# for the scope (the argument path filters through it the same way).
# In a git tree, tracked files only (.worktrees is untracked and
# excluded); untracked files are the author's to stage, and the hook
# lints staged files directly. Outside a git tree, a pruned find
# takes over.
scope_files() {
  local rc=0
  if git rev-parse --git-dir >/dev/null 2>&1; then
    git ls-files | grep -E '\.md$' || rc=$?
    # Fail closed on a listing tool error, the same way check() does:
    # a broken grep here would otherwise degrade to "no in-scope files"
    # and the lint would pass on an empty set.
    if [ $rc -gt 1 ]; then
      echo "prose-lint: git ls-files listing failed (grep rc=$rc)" >&2
      return 1
    fi
  else
    find . \( -name .git -o -name .worktrees -o -name .devenv -o -name node_modules \) -prune -o \
      -type f -name '*.md' -print | sed 's|^\./||'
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
    # names candidates get a relative-clause post-filter, judged per
    # candidate: a line can hold both a relative-clause candidate and
    # a real tell, and one must not mask the other.
    if [ "$label" = "names" ]; then
      local src cands c
      src=$(sed -n "${line%%:*}p" "$file")
      cands=$(names_candidates "$src")
      [ -n "$cands" ] || continue
      while IFS= read -r c; do
        printf '%s:%s: [names] %s\n' "$file" "${line%%:*}" "$c"
        kept=$((kept + 1))
      done <<< "$cands"
      continue
    fi
    # ride and dial: grep output is lineno:match, so prefix the file
    # and label for a consistent file:lineno: [label] matched-text line.
    printf '%s:%s: [%s] %s\n' "$file" "${line%%:*}" "$label" "${line#*:}"
    kept=$((kept + 1))
  done <<< "$out"
  # Return 1 only when at least one real hit survived the filter.
  [ $kept -gt 0 ] && return 1
  return 0
}

# names_candidates prints one line per path-verb tell on the source
# line: every "name[s|d|ing] <article> <gap...> <path-noun>" candidate
# that is NOT a noun heading a relative clause. The relative-clause
# test is a finite-verb lookahead: the word after the path noun is a
# pronoun or a common verb (NAMES_REL_WORDS) AND a further word
# follows — the verb of the clause ("the cache name the file uses is
# the key", "the display name the invitation carries"). A pronoun at
# the end of the sentence ("names the file it") or a non-verb word
# leaves the noun the object of "name" (the tell), so it survives. The
# gap is capped at two words, matching NAMES_RE. Pure bash word
# splitting — no awk, whose ERE dialect (interval expressions, \b)
# differs across implementations and would make this fragile.
names_candidates() {
  local src="$1"
  local -a words
  read -ra words <<< "$src"
  local i n=${#words[@]} w art j noun_idx w1 w2 cand tok
  # Strip sentence punctuation from every token: "file." must match the
  # path-noun set and "uses." must reach the relative-word set, or the
  # most common tell shape ("names a file.") and the most natural FP
  # phrasing ("the name the file uses.") both break. Punctuation is
  # stripped from a copy used for matching; the printed candidate keeps
  # the original words.
  local -a clean
  clean=()
  for tok in "${words[@]}"; do
    clean+=("$(printf '%s' "$tok" | tr -d '.,;:!?()\"'"''")")
  done
  i=0
  while [ $i -lt $n ]; do
    w="${clean[$i]}"
    case "$w" in
      name|names|named|naming) ;;
      *) i=$((i + 1)); continue ;;
    esac
    art="${clean[$((i + 1))]:-}"
    case "$art" in
      a|an|the) ;;
      *) i=$((i + 1)); continue ;;
    esac
    # Walk the gap (0-2 words) to the first path noun. A non-path word
    # beyond the two-word gap cap ends the search: NAMES_RE would not
    # have matched a candidate here either.
    noun_idx=-1
    for ((j = i + 2; j < n; j++)); do
      case "${clean[$j]}" in
        file|files|path|paths|directory|directories|binding|bindings|location|locations)
          noun_idx=$j
          break
          ;;
      esac
      if [ $((j - i - 2)) -ge 2 ]; then
        break
      fi
    done
    if [ $noun_idx -ge 0 ]; then
      w1="${clean[$((noun_idx + 1))]:-}"
      w2="${clean[$((noun_idx + 2))]:-}"
      # Drop only when the article is "the" AND the word after the path
      # noun is a pronoun or common verb AND a further word follows (the
      # clause's verb): the finite-verb shape of a relative clause ("the
      # cache name the file uses is the key"). The "the"-only guard is
      # deliberate: a relative clause needs the definite article, so
      # "names a file that/it + verb" is always the tell (the object
      # carries the clause) and must survive. Everything else survives
      # as a tell — the bias is toward flagging.
      if [ "$art" = "the" ] && [ -n "$w1" ] && [ -n "$w2" ] && printf '%s' "$w1" | grep -qxE "$NAMES_REL_WORDS"; then
        : # dropped — noun heading a relative clause
      else
        cand=""
        for ((j = i; j <= noun_idx; j++)); do
          cand="${cand:+$cand }${words[$j]}"
        done
        printf '%s\n' "$cand"
      fi
    fi
    # Advance past the name we just judged (or past the name alone).
    if [ $noun_idx -ge 0 ]; then
      i=$((noun_idx + 1))
    else
      i=$((i + 1))
    fi
  done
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
# with the per-candidate relative-clause filter applied. A grep tool
# error (rc 2) is a failure, not a clean pass.
has_hit() {
  grep -qiE "$RIDE_RE|$DIAL_RE" "$1" && return 0
  local out line rc=0
  out=$(grep -nE "$NAMES_RE" "$1") || rc=$?
  [ $rc -gt 1 ] && return 2
  [ -z "$out" ] && return 1
  while IFS= read -r line; do
    local src cands
    src=$(sed -n "${line%%:*}p" "$1")
    cands=$(names_candidates "$src")
    [ -n "$cands" ] && return 0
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
  cat > "$tmp/bad-names-mixed.md" <<'EOF'
The cache name the file uses is fine, but the daemon names a binding too.
EOF
  cat > "$tmp/bad-names-end.md" <<'EOF'
The daemon names a file.
The config names a file that must exist.
The entry names a file it hashes.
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
  for bad in bad-names bad-names-gap bad-names-a bad-names-plural bad-names-inflected bad-names-mixed bad-names-end bad-ride bad-dial; do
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

# Resolve a path argument to a repo-relative, existing file. prek
# passes repo-root-relative paths (docs/b.md); a manual run may pass
# paths relative to the caller's cwd, which is not the repo root. The
# caller's cwd is captured before the cd to the repo root, so a
# cwd-relative path still resolves. in_scope only ever sees the
# repo-relative form.
caller_cwd="$PWD"
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

resolve_arg() {
  local a="$1" r
  # Repo-root-relative (prek's form) and absolute both resolve here.
  if [ -f "$a" ]; then
    r="$(realpath --relative-to="$root" "$a" 2>/dev/null)" || r="$a"
    printf '%s' "$r"
    return 0
  fi
  # Caller-cwd-relative (a manual run from another directory).
  if [ -f "$caller_cwd/$a" ]; then
    r="$(realpath --relative-to="$root" "$caller_cwd/$a" 2>/dev/null)" || r="$a"
    printf '%s' "$r"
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
  # Capture the listing into a variable, not a process substitution:
  # a process substitution's exit status is never observed by the
  # parent, so scope_files' fail-closed return would be silently
  # dropped and a broken grep would degrade to "no in-scope files".
  listing=$(scope_files) || exit 1
  while IFS= read -r f; do
    if in_scope "$f"; then
      files+=("$f")
    fi
  done <<< "$listing"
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
