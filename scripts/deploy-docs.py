#!/usr/bin/env python3
"""Deploy versioned documentation to the gh-pages branch with
mike (#374, the msks pattern).

Zensical has no native versioning support; the official bridge is
squidfunk's fork of mike (installed from GitHub in CI — it is not
published on PyPI). This script drives that fork's Python API:

1. sync the local gh-pages branch from origin (the branch
   itself is created by mike's first deploy — without the sync,
   deploying would clobber every earlier version),
2. build the docs with ``zensical build``, with
   ``MIKE_DOCS_VERSION`` exported so the site prefixes its URLs
   with the version,
3. commit ``site/`` into a versioned subdirectory of gh-pages,
   refresh the ``latest`` alias as HTML redirect pages (GitHub
   Pages does not serve symlinks), and rewrite ``versions.json``,
4. write a root ``index.html`` redirecting to the ``latest``
   alias, and
5. keep the root ``recipe/index.html`` redirect in step with that
   default: the hall's signup page, the invite mails, and the docs
   fences carry the bare recipe URL, and mike keeps every page
   under its version directory (#596).

The version comes from the ``MIKE_DOCS_VERSION`` environment
variable (set by the docs workflow from the pushed tag, or
``dev`` for main's in-flight view). Run from the repository root;
the caller pushes gh-pages afterwards.
"""

from __future__ import annotations

import os
import sys

# ty cannot resolve the import: mike (the squidfunk fork the
# docs workflow pins) lives in the workflow's own environment,
# not the venv the checker reads — the script runs there, not
# in the dev shell.
from mike import commands, git_utils, utils  # ty: ignore[import-not-found]

GH_PAGES_BRANCH = "gh-pages"
LATEST_ALIAS = "latest"
DEV_VERSION = "dev"


def sync_gh_pages() -> None:
    """Create or fast-forward the local gh-pages branch from origin."""
    git_utils.update_from_upstream("origin", GH_PAGES_BRANCH)


def deploy_version(version: str) -> None:
    """Build the site and commit it as a versioned gh-pages
    deployment. A release deploy holds the ``latest`` alias; the
    dev view never does — main pushes far outnumber tags, and an
    unconditional alias update would hand the site's root to
    unreleased docs minutes after every merge."""
    cfg = utils.load_config()
    aliases = [] if version == DEV_VERSION else [LATEST_ALIAS]
    with commands.deploy(
        cfg,
        version,
        aliases=aliases,
        update_aliases=True,
        alias_type=commands.AliasType.redirect,
    ):
        utils.build(None, version)


def set_default_redirect(version: str) -> None:
    """Point the gh-pages root index.html at the latest alias —
    or, before any release has created it, at the deployed view:
    the first deploy is main's dev, and the root must land
    somewhere."""
    try:
        commands.set_default(LATEST_ALIAS)
    except ValueError:
        commands.set_default(version)


def default_view(version: str) -> str:
    """The view the pointer pages aim at: the latest alias when a
    release has created it, else the deployed view. This reads the
    alias state; set_default_redirect writes the root index."""
    for info in commands.list_versions():
        if LATEST_ALIAS in info.aliases:
            return LATEST_ALIAS
    return version


def refresh_recipe_redirect(view: str) -> None:
    """Keep the root-level /recipe/ redirect in step with the root.

    The hall's signup page, the invite mails, and the docs fences
    carry the bare recipe URL: the docs site's /recipe/ path. Mike
    keeps every page under its version directory, so the site
    itself never serves that path. This commits the root redirect
    page that lands readers on the recipe in the view the root
    serves, so old links keep landing. The page uses mike's own
    redirect template — the root index and the alias pages are the
    same shape. The workflow pins mike by commit SHA, so the
    template's surface is stable for the pin's life."""
    t = commands._redirect_template()
    page = t.render(href="../{}/recipe/".format(view))
    with git_utils.Commit(
        GH_PAGES_BRANCH,
        "Refreshed the /recipe/ redirect to {} with mike {}".format(
            view, commands.app_version
        ),
    ) as commit:
        commit.add_file(git_utils.FileInfo("recipe/index.html", page))


def main() -> int:
    version = os.environ.get("MIKE_DOCS_VERSION", "")
    if not version:
        print(
            "MIKE_DOCS_VERSION is not set — pass the docs version to "
            "deploy (e.g. 1.2.3, or dev for the in-flight view)",
            file=sys.stderr,
        )
        return 1

    sync_gh_pages()
    try:
        deploy_version(version)
        set_default_redirect(version)
    except git_utils.GitEmptyCommit:
        # Re-deploying unchanged docs makes mike roll back the empty
        # commit; that is a successful no-op, not an error. The
        # pointer page below still gets its check: the docs can sit
        # still while a redirect drifts.
        print("docs unchanged since the last deploy — nothing to commit")
    try:
        refresh_recipe_redirect(default_view(version))
    except git_utils.GitEmptyCommit:
        # The redirect already points where the root points.
        pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
