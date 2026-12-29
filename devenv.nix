{ pkgs
, lib
, config
, ...
}:

{
  # The Go toolchain. devenv.lock pins nixpkgs, so dev and CI get the
  # identical toolchain (issue #3: "identical in dev and CI").
  languages.go.enable = true;

  # The docs toolchain (#374): zensical is a Python tool, and the docs
  # script keeps it in a venv under the devenv state dir, pinned to the
  # version .github/workflows/docs.yml pins. The project itself stays
  # Go — python exists here for the docs build and serve only.
  languages.python.enable = true;

  # sqlc generates the ledger's typed query layer (#32): the schema
  # and the queries live in internal/ledger/*.sql, the generated Go
  # is committed under internal/ledger/queries/, and `sqlc generate`
  # (in this shell — same pinned version in dev and CI) is the only
  # way to change it. CI fails the build when the committed code is
  # stale, so drift cannot ship.
  #
  # golangci-lint joins the shell's PATH for the deps workflow's
  # lint gate (#456); the golangci-lint git hook below runs this
  # same package.
  packages = [ pkgs.sqlc pkgs.golangci-lint ];

  # The phase-0 inner loop: guildhall, guild, and a mock engine.
  # All three are live (issues #8, #12, #16, #17): the guildhall
  # serves /node (the daemon's WebSocket link) and POST
  # /v1/chat/completions (the OpenAI-facing relay); the daemon dials
  # in as n_dev_1, supervises the mock engine, advertises capacity on
  # the welcome heartbeat and on change, and runs the jobs the relay
  # routes to it — an external engine in dev is architecturally
  # honest (issue #3; DESIGN: node anatomy). dev/engine.json names
  # the engine and its model; the loop seeds it as the state dir's
  # engine.json, and the daemon's --engine flag defaults to that
  # (#252: the state dir is the daemon's whole configuration). Kill
  # the mock-engine process under `devenv up` and the
  # guildhall log shows the node flip to unhealthy; bring it back and
  # curl the chat endpoint — the whole supervision and relay story in
  # one loop. Process order needs no dependency wiring: the daemon's
  # reconnect backoff covers the guildhall not being up yet, and its
  # health probe and re-benchmark cover the engine not being up yet.
  # The daemon-spawns-its-engine path (the pinned real engine) is
  # exercised by the daemon's tests and later the
  # e2e pinned lane, not by this loop. Node identity (issue #242)
  # keeps this loop manual: the dev daemon authenticates the fixture
  # way, and `guild attach` lives in scripts/attach-lane.sh against
  # a scratch guildhall. The flow needs a writable identity, never
  # this loop's committed fixture. The ledger store (issue #32) opens
  # at boot — dev/ledger.db, the dev member seeded — and takes the
  # relay's writes: metering rows (#33), spend entries (#34 — the
  # dev member debits, the daemon node's bound member earns); the
  # remaining writers (#35–#36) land on the same store.
  #
  # The dev fixture binds both dev nodes to the `demo` member
  # (the node-tokens file's entry-object shape) so the credit leg has a
  # counterparty in the loop; the floor and rate defaults are
  # guildhall's --floor and --rate flags. The dev member's balance
  # only descends — when it hits the floor, delete dev/ledger.db
  # to start the tab over. (A store that ever fails to open on a
  # migration is deleted the same way: the dev ledger is throwaway.)
  # The Book of Rates (#42) is in the loop too: dev/catalog.json is
  # the founder-curated fixture (mock-8b-q4 at t1, in 1 / out 2 groats
  # per K), and the guildhall's --catalog/--catalog-key pair loads it,
  # signs it, and pushes it to the daemon as PROTOCOL.md §4's
  # catalog.update — and the daemon's verify-before-load (#43) gates
  # on it: the signature against the pinned public half, then every
  # file of the entry's gguf set hashed in place (dev/engine.json
  # declares the container and the directory, dev/weights) before the
  # model may load, advertise, or serve a job. No verified catalog, no
  # model — the guildhall routes nothing to an unverified node. The
  # key is minted on first run and gitignored: dev-only trust root,
  # never committed. The catalog prices the loop: a manifest entry's
  # halves bill both legs of the spend entry, and its tier band — not
  # the flags — is mock-8b-q4's plausibility ceiling (see the
  # mock-engine's pacing note below).
  processes = {
    guildhall.exec = ''
      # The catalog key (#42) is minted on first run — dev-only, never
      # committed, the same fixture discipline as the dev tokens. The
      # public half lands beside it: the dev loop's guild process
      # seeds it into the state dir as the daemon's trust root (#252),
      # and the daemon refuses every catalog the private half did not
      # sign. Both halves are deleted together to re-mint — a pub half
      # without its key pins a key nobody holds, and the guild process
      # re-seeds the state dir's copy on every run.
      if [ ! -f dev/catalog-key.pem ] || [ ! -f dev/catalog.pub ]; then
        ${pkgs.go}/bin/go run ./guildhall catalog keygen -o dev/catalog-key.pem > dev/catalog.pub 2>/dev/null
      fi
      # --auth=false is the dev loop's explicit posture (#53): member
      # keys are the production default, and the loop opts out by
      # naming the flag, never by silence.
      # --founder chrism is the dev loop's trust root: chrism's
      # drafts self-execute, the code mints at once, and the signup
      # URL comes back in the CLI reply. Invite mail stays off — the
      # loop names no SMTP relay — so the code is hand-delivered.
      # --smtp-addr and --smtp-from on the line below turn mail on.
      exec ${pkgs.go}/bin/go run ./guildhall --addr 127.0.0.1:8093 --auth=false --founder chrism --node-tokens dev/node-tokens.json --ledger dev/ledger.db --catalog dev/catalog.json --catalog-key dev/catalog-key.pem
    '';
    guild.exec = ''
      # The state dir is the daemon's whole configuration (#252): all
      # three fixtures are seeded — node.json from the dev node-tokens
      # file the guildhall reads (re-seeded on every run; the node-tokens
      # file is the source; the umask keeps it 0600 from first write),
      # the engine config, and the trust root the dev guildhall signs
      # with. dev/state/ is gitignored (a bearer-secret-shaped file
      # never enters the repo). The serve line is bare: no --engine,
      # no --catalog-key — both resolve to the state dir's own files.
      mkdir -p dev/state
      (umask 077; ${pkgs.jq}/bin/jq -n --arg id n_dev_1 \
        --arg tok "$(${pkgs.jq}/bin/jq -r '.n_dev_1.token' dev/node-tokens.json)" \
        '{node_id: $id, token: $tok}' > dev/state/node.json)
      # The catalog key is minted by the guildhall process on first
      # run; wait bounded for the public half — non-empty, because
      # the keygen redirect creates the file before the compiler
      # finishes — then seed it as the state dir's pin. A cold
      # compile can take the better part of a minute.
      i=0
      while [ ! -s dev/catalog.pub ] && [ "$i" -lt 300 ]; do
        sleep 0.2
        i=$((i + 1))
      done
      if [ ! -s dev/catalog.pub ]; then
        echo "guild lane: dev/catalog.pub never appeared — is the guildhall process up?" >&2
        exit 1
      fi
      cp dev/engine.json dev/state/engine.json
      cp dev/catalog.pub dev/state/catalog.pub
      exec ${pkgs.go}/bin/go run ./guild serve --hall http://127.0.0.1:8093 --state dev/state
    '';
    mock-engine.exec = ''
      # 25ms per token ≈ 40 tok/s: honestly inside the t1 tier band the
      # dev catalog prices mock-8b-q4 at, so the plausibility check
      # judges real numbers in dev — the mock earns its credit instead
      # of being voided for impossible speed.
      exec ${pkgs.go}/bin/go run ./dev/mockengine --addr 127.0.0.1:8081 --model mock-8b-q4 --parallel 2 --token-delay 25ms
    '';
  };

  # https://devenv.sh/git-hooks/
  git-hooks.hooks = {
    nixpkgs-fmt.enable = true;

    gofmt = {
      enable = true;
      name = "gofmt";
      description = "Format Go sources";
      entry = "${pkgs.go}/bin/gofmt -l -w";
      files = "\\.go$";
      language = "system";
    };

    go-vet = {
      enable = true;
      name = "go-vet";
      description = "go vet";
      entry = "${pkgs.writeShellScript "go-vet-hook" ''
        if [ -f go.mod ]; then
          ${pkgs.go}/bin/go vet ./...
        else
          echo "go-vet: no go.mod at the repo root — skipping"
        fi
      ''}";
      files = "\\.go$";
      language = "system";
    };

    gocyclo = {
      enable = true;
      name = "gocyclo";
      description = "Cyclomatic complexity gate (fail over 15, runtime code only)";
      entry = "${pkgs.writeShellScript "gocyclo-hook" ''
        # Runtime code only: table-driven tests legitimately nest
        # (cases × subtests × branches), so _test.go is out of scope.
        declare -a runtime=()
        for f in "$@"; do
          case "$f" in
            *_test.go) ;;
            *) runtime+=("$f") ;;
          esac
        done
        if [ ''${#runtime[@]} -eq 0 ]; then
          exit 0
        fi
        # Fail closed on tool errors: gocyclo 0.6.0 exits 0 with the
        # message on *stderr* when it cannot read a file, so an
        # stdout-only check would pass the gate on IO errors.
        tmp=$(mktemp)
        out=$(${pkgs.gocyclo}/bin/gocyclo -over 15 "''${runtime[@]}" 2>"$tmp"); rc=$?
        if [ -s "$tmp" ]; then
          cat "$tmp" >&2
          echo "gocyclo: tool error — failing closed" >&2
          rm -f "$tmp"
          exit 1
        fi
        rm -f "$tmp"
        if [ -n "$out" ] || [ $rc -ne 0 ]; then
          echo "gocyclo: runtime functions over complexity 15:"
          echo "$out"
          exit 1
        fi
      ''}";
      files = "\\.go$";
      language = "system";
    };

    golangci-lint = {
      enable = true;
      name = "golangci-lint";
      description = "golangci-lint — dupl on runtime code (tests excluded), file-length cap on all files (#9), 80-column line gate on all files (#98), unused-code check (#373), correctness linters: staticcheck, errcheck, errorlint, unparam, gocritic, ineffassign, wastedassign, copyloopvar, misspell (#425); config verified every commit";
      entry = "${pkgs.writeShellScript "golangci-lint-hook" ''
        set -e
        ${pkgs.golangci-lint}/bin/golangci-lint config verify
        if [ -f go.mod ]; then
          ${pkgs.golangci-lint}/bin/golangci-lint run
        else
          echo "golangci-lint: no go.mod at the repo root — config verified, run skipped"
        fi
      ''}";
      # golangci-lint is a built-in hook id in git-hooks.nix; its default
      # files filter ("\\.go$") would skip non-Go commits — override so
      # the config is verified on every commit, as the description says.
      always_run = true;
      language = "system";
    };

    sqlc = {
      enable = true;
      name = "sqlc";
      description = "Generated ledger queries must be fresh — sqlc generate, fail on diff (#32)";
      entry = "${pkgs.writeShellScript "sqlc-hook" ''
        # Regenerate and fail if the committed code drifted: the
        # generated layer must match queries.sql exactly, or the
        # compile-time checking it exists for is a fiction. The
        # regenerate already ran — the fresh files are in the
        # working tree; the developer stages and commits them.
        ${pkgs.sqlc}/bin/sqlc generate
        if ! git diff --exit-code -- internal/ledger/queries/ >/dev/null; then
          echo "sqlc: internal/ledger/queries/ is stale — the regenerated files are already in your working tree; stage them and commit" >&2
          git diff -- internal/ledger/queries/ >&2
          exit 1
        fi
      ''}";
      # devenv.nix and devenv.lock match on purpose: a sqlc version
      # bump (a nixpkgs input update) can change generated output
      # without any .sql edit — the hook must fire for it too.
      files = "^(internal/ledger/.*\\.sql|internal/ledger/queries/.*|sqlc\\.yaml|devenv\\.(nix|lock))$";
      language = "system";
    };

    prose-lint = {
      enable = true;
      name = "prose-lint";
      description = "docs prose lint — AGENTS.md banned-verb tells: ride/dial in every form, 'names <path>' (#204)";
      entry = "${pkgs.writeShellScript "prose-lint-hook" ''
        ${pkgs.bash}/bin/bash "$(git rev-parse --show-toplevel)/scripts/prose-lint.sh" "$@"
      ''}";
      # Only the markdown the lint scopes: docs/, READMEs, and the
      # root-level chapters (#374). AGENTS.md matches the pattern but
      # the script's in_scope skips it — the rules document carries
      # the banned words as examples.
      files = "^(docs/.*\\.md|.*README\\.md|[^/]+\\.md)$";
      language = "system";
    };
  };

  # https://devenv.sh/scripts/
  # The dev-loop entry points (issue #50). Each command is a thin
  # pointer at a file under scripts/, and no logic lives inline
  # here. Each file also runs directly from a checkout
  # (scripts/build.sh). Every run needs the devenv shell: the
  # toolchain is nix-provisioned and exists only there. Each
  # script opens with a DEVENV_ROOT guard and refuses a run from
  # anywhere else. A host go would half-run a cgo build, and a
  # host gofmt would reformat with unpinned rules. $DEVENV_ROOT
  # pins the wiring to the working tree, so edits to the files
  # apply without rebuilding the shell.
  scripts = {
    build.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/build.sh" "$@"
    '';
    fmt.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/fmt.sh" "$@"
    '';
    prose-lint.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/prose-lint.sh" "$@"
    '';
    docs.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/serve-docs.sh" "$@"
    '';
    attach-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/attach-lane.sh" "$@"
    '';
    catalog-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/catalog-lane.sh" "$@"
    '';
    release-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/release-lane.sh" "$@"
    '';
    mock-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/mock-lane.sh" "$@"
    '';
    guild-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/guild-lane.sh" "$@"
    '';
    signup-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/signup-lane.sh" "$@"
    '';
    absence-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/absence-lane.sh" "$@"
    '';
    token-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/token-lane.sh" "$@"
    '';
    pi-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/pi-lane.sh" "$@"
    '';
    chaos-lane.exec = ''
      ${pkgs.bash}/bin/bash "$DEVENV_ROOT/scripts/chaos-lane.sh" "$@"
    '';
  };

  # https://devenv.sh/basics/
  # The banner goes to stderr on purpose: `devenv shell -- <cmd>`
  # must keep stdout clean for the command itself, or anything that
  # captures it (the CI gofmt gate) captures the banner too — that
  # was review finding #1 / a real red CI run on PR #5.
  # Every banner line stays within 79 characters (#301) so the banner
  # never wraps in a standard-width terminal. The curl example wraps
  # with shell continuations, and its JSON payload splits between
  # tokens — a newline there is valid JSON whitespace, so the copied
  # command stays one valid request.
  enterShell = ''
    # The Go module cache must not live in the working tree (#211). devenv
    # points GOPATH at <project-root>/.devenv/state/go, and a git worktree is
    # its own project root, so each worktree grows a read-only pkg/mod there.
    # Go marks module-cache entries read-only, so `git worktree remove` and
    # `rm -rf` cannot delete them: a merged worktree's directory survives and
    # needs a manual `chmod -R u+w`. A per-user cache dir keeps worktrees lean
    # and deletable, and downloads the modules once for all of them instead of
    # once per worktree. GOPATH stays where devenv put it; only the module
    # cache — the read-only part — moves.
    go_cache_root="$HOME/.cache"
    if [ -n "$XDG_CACHE_HOME" ]; then go_cache_root="$XDG_CACHE_HOME"; fi
    export GOMODCACHE="$go_cache_root/inferguild/go-mod"
    mkdir -p "$GOMODCACHE"
    echo "inferguild devenv — the phase-0 inner loop" >&2
    echo "" >&2
    echo "  devenv up" >&2
    echo "      guildhall: ws /node + http /v1/chat/completions" >&2
    echo "      guild + mock-engine on http://127.0.0.1:8081" >&2
    echo "" >&2
    echo "  the spike's first request:" >&2
    echo "  curl -N http://127.0.0.1:8093/v1/chat/completions \\" >&2
    echo "       -H 'content-type: application/json' \\" >&2
    echo "       -d '{\"model\":\"mock-8b-q4\",\"stream\":true," >&2
    echo "           \"messages\":[{\"role\":\"user\"," >&2
    echo "                        \"content\":\"hello guild\"}]}'" >&2
    echo "" >&2
    echo "  dev-loop commands (each a scripts/*.sh):" >&2
    echo "      build, fmt, prose-lint" >&2
    echo "      attach-lane, catalog-lane, mock-lane, token-lane" >&2
    echo "      guild-lane, signup-lane, absence-lane, release-lane" >&2
    echo "      chaos-lane (random kills, ledger consistency)" >&2
    echo "" >&2
    echo "  the docs preview: docs — strict build, serves on the loopback (#374)" >&2
  '';

  # https://devenv.sh/tests/
  enterTest = ''
    go version
  '';
}
