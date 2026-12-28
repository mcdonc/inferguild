#!/usr/bin/env python3
"""The coverage gate's analysis half (issue #438).

The lane (scripts/coverage-gate.sh) runs the suite with
``-coverpkg=./...`` and a profile, asks ``go tool cover -func`` for
the function table, then hands both to this script. The cross-package
flag is the point: a statement exercised by another package's test
counts as covered, which is how the ledger's SQLite tests cover the
sqlc-generated queries.

The profile lists one block per line. Each test binary writes the
whole instrumented tree, so a block appears once per binary and the
count column says whether that binary reached it. Mode "set" makes
the merge a max: a block is covered when any binary reached it.

A block belongs to the function whose start line is the nearest one
at or above it in the same file. The function table comes from
``go tool cover -func``, which parses the sources named by the
profile, so it lists every function, covered or not.

The exclusions file records the functions the 100% rule exempts:
one ``<path>:<function>`` entry per line, ``<path>:*`` for a whole
file, ``<path>:/<regex>/`` for blocks whose source text matches
(the generated layer's unreachable arms). The gate fails when any
uncovered statement sits outside the list.

Exit status: 0 when the tree is clean, 1 when uncovered statements
remain, 2 on a usage or input error.
"""

from __future__ import annotations

import argparse
import re
import sys
from collections import defaultdict

MODULE = "github.com/mcdonc/inferguild/"


def fail(msg: str) -> None:
    print(f"coverage-gate: {msg}", file=sys.stderr)
    sys.exit(2)


def rel(path: str) -> str:
    """Strip the module prefix; unknown roots stay as-is."""
    if path.startswith(MODULE):
        return path[len(MODULE):]
    return path


FUNC_LINE = re.compile(r"^(\S+\.go):(\d+):")


def parse_funcmap(path: str) -> dict[str, list[tuple[int, str]]]:
    """file -> sorted [(start line, function name)]."""
    out: dict[str, list[tuple[int, str]]] = defaultdict(list)
    with open(path) as fh:
        for line in fh:
            m = FUNC_LINE.match(line)
            if not m:
                continue
            cols = [c for c in line.split("\t") if c.strip()]
            if len(cols) < 2:
                continue
            out[rel(m.group(1))].append((int(m.group(2)), cols[1].strip()))
    for entries in out.values():
        entries.sort()
    return out


def parse_profile(path: str) -> dict[str, tuple[int, int]]:
    """block location -> (statement count, max hit count)."""
    out: dict[str, tuple[int, int]] = {}
    with open(path) as fh:
        for line in fh:
            if line.startswith("mode:"):
                continue
            parts = line.split()
            if len(parts) != 3:
                fail(f"malformed profile line: {line!r}")
            loc, stmts, hits = parts
            count, covered = out.get(loc, (0, 0))
            out[loc] = (int(stmts), max(covered, int(hits)))
    return out


def parse_exclusions(path: str) -> set[tuple[str, str]]:
    out: set[tuple[str, str]] = set()
    with open(path) as fh:
        for line in fh:
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            if ":" not in line:
                fail(f"malformed exclusion {line!r}: want <path>:<function>")
            out.add(tuple(line.split(":", 1)))
    return out


def pattern_entries(
    excluded: set[tuple[str, str]],
) -> dict[str, list[re.Pattern]]:
    """path -> compiled /pattern/ entries."""
    out: dict[str, list[re.Pattern]] = defaultdict(list)
    for path, name in excluded:
        if name.startswith("/") and name.endswith("/"):
            out[path].append(re.compile(name[1:-1]))
    return out


def block_text(path: str, rest: str) -> str:
    """The source text a profile block covers, plus five lines of
    leading context. An if-arm's block starts at the return or at
    the if itself, and the condition it answers sits above; five
    lines reaches the enclosing call. Best effort."""
    span = rest.split(",")[0]
    start = int(span.split(".")[0])
    end = int(rest.split(",")[1].split(".")[0])
    try:
        with open(path) as fh:
            lines = fh.readlines()
    except OSError:
        return ""
    return "".join(lines[max(start - 6, 0):end])


def block_matches(
    patterns: list[re.Pattern], path: str, blocks: dict[str, tuple[int, int]],
) -> bool:
    """Whether any block of the file matches any pattern."""
    for loc in blocks:
        fullpath, rest = loc.split(":", 1)
        if rel(fullpath) != path:
            continue
        if any(p.search(block_text(path, rest)) for p in patterns):
            return True
    return False


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--profile", required=True)
    ap.add_argument("--funcmap", required=True)
    ap.add_argument("--exclusions", required=True)
    args = ap.parse_args()

    funcmap = parse_funcmap(args.funcmap)
    blocks = parse_profile(args.profile)
    excluded = parse_exclusions(args.exclusions)

    # Every function named in the exclusions must exist, and every
    # pattern must match at least one block in the file it names,
    # or the list drifted from the tree and the gate would skip
    # nothing silently.
    known = {
        (f, name) for f, entries in funcmap.items() for _, name in entries
    }
    files = set(funcmap)
    patterns = pattern_entries(excluded)
    for path, name in excluded:
        if name == "*":
            if path not in files:
                fail(f"exclusion names a file with no functions: {path}")
        elif name.startswith("/") and name.endswith("/"):
            if not any(f == path for f in {rel(b.split(":")[0]) for b in blocks}):
                fail(f"exclusion pattern names a file with no blocks: {path}")
            if not block_matches(patterns[path], path, blocks):
                fail(f"exclusion pattern matches no block: {path}:{name}")
        elif (path, name) not in known:
            fail(f"exclusion names a function that does not exist: "
                 f"{path}:{name}")

    # (file, function) -> uncovered statement count.
    gaps: dict[tuple[str, str], int] = defaultdict(int)
    exempt = 0
    for loc, (stmts, covered) in blocks.items():
        if covered or stmts == 0:
            continue
        fullpath, rest = loc.split(":", 1)
        line = int(rest.split(".", 1)[0])
        path = rel(fullpath)
        owner = None
        for start, name in funcmap.get(path, []):
            if start <= line:
                owner = name
            else:
                break
        key = (path, owner or "<no function>")
        if (path, "*") in excluded or (path, owner or "") in excluded:
            exempt += stmts
            continue
        if path in patterns and any(
            p.search(block_text(path, rest)) for p in patterns[path]
        ):
            exempt += stmts
            continue
        gaps[key] += stmts

    total = sum(gaps.values())
    for (path, name), count in sorted(
        gaps.items(), key=lambda kv: (-kv[1], kv[0])
    ):
        print(f"coverage-gate: {path}: {name}: {count} statement(s)")
    print(
        f"coverage-gate: {total} uncovered statement(s) in {len(gaps)} "
        f"function(s); {exempt} statement(s) exempt"
    )
    if total:
        print(
            "coverage-gate: FAIL — cover them or record the exclusion",
            file=sys.stderr,
        )
        sys.exit(1)
    print("coverage-gate: every statement covered (or exempt)")


if __name__ == "__main__":
    main()
