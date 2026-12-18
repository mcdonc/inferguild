{ pkgs
, lib
, config
, ...
}:

{
  # The Go toolchain. devenv.lock pins nixpkgs, so dev and CI get the
  # identical toolchain (issue #3: "identical in dev and CI").
  languages.go.enable = true;

  # sqlc generates the ledger's typed query layer (#32): the schema
  # and the queries live in internal/ledger/*.sql, the generated Go
  # is committed under internal/ledger/queries/, and `sqlc generate`
  # (in this shell — same pinned version in dev and CI) is the only
  # way to change it. CI fails the build when the committed code is
  # stale, so drift cannot ship.
  packages = [ pkgs.sqlc ];

  # The phase-0 inner loop: guildhall, beadle, and a mock engine.
  # All three are live (issues #8, #12, #16, #17): the guildhall
  # serves /node (the beadle's WebSocket link) and POST
  # /v1/chat/completions (the OpenAI-facing relay); the beadle dials
  # in as n_dev_1, supervises the mock engine, advertises capacity on
  # the welcome heartbeat and on change, and runs the jobs the relay
  # routes to it — an external engine in dev is architecturally
  # honest (issue #3; DESIGN: node anatomy). dev/engine.json names
  # the engine and its model; the beadle's -engine flag defaults to
  # that file. Kill the mock-engine process under `devenv up` and the
  # guildhall log shows the node flip to unhealthy; bring it back and
  # curl the chat endpoint — the whole supervision and relay story in
  # one loop. Process order needs no dependency wiring: the beadle's
  # reconnect backoff covers the guildhall not being up yet, and its
  # health probe and re-benchmark cover the engine not being up yet.
  # The beadle-spawns-its-engine path (the pinned real engine) is
  # exercised by the engine package's spawn-mode tests and later the
  # e2e pinned lane, not by this loop. Node identity (issue #20)
  # keeps this loop manual: the dev beadle authenticates the fixture
  # way, and the §2 device flow lives in the inferguild:link-lane
  # task against a scratch guildhall — the flow needs a writable
  # tokens file (Mint writes into whatever -tokens points at), never
  # this loop's committed fixture. The ledger store (issue #32) opens
  # at boot — dev/ledger.db, the dev member seeded — and takes the
  # relay's writes: metering rows (#33), spend entries (#34 — the
  # dev member debits, the beadle node's bound member earns); the
  # remaining writers (#35–#36) land on the same store.
  #
  # The dev fixture binds both dev nodes to the `beadle` member
  # (the tokens file's entry-object shape) so the credit leg has a
  # counterparty in the loop; the floor and rate defaults are
  # guildhall's -floor and -rate flags. The dev member's balance
  # only descends — when it hits the floor, delete dev/ledger.db
  # to start the tab over. (A store that ever fails to open on a
  # migration is deleted the same way: the dev ledger is throwaway.)
  # The Book of Rates (#42) is in the loop too: dev/catalog.json is
  # the founder-curated fixture (mock-8b-q4 at t1, in 1 / out 2 groats
  # per K), and the guildhall's -catalog/-catalog-key pair loads it,
  # signs it, and pushes it to the beadle as PROTOCOL.md §4's
  # catalog.update — and the beadle's verify-before-load (#43) gates
  # on it: the signature against the pinned public half, then every
  # shard hashed (dev/weights/mock-8b-q4.gguf, the local source in
  # dev/engine.json standing in for the download) before the model
  # may load, advertise, or serve a job. No verified catalog, no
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
      # public half lands beside it: the beadle pins it (-catalog-key)
      # and refuses every catalog the private half did not sign. Both
      # halves are deleted together to re-mint — a pub half without
      # its key pins a key nobody holds.
      if [ ! -f dev/catalog-key.pem ] || [ ! -f dev/catalog.pub ]; then
        ${pkgs.go}/bin/go run ./guildhall catalog keygen -o dev/catalog-key.pem > dev/catalog.pub 2>/dev/null
      fi
      exec ${pkgs.go}/bin/go run ./guildhall -addr 127.0.0.1:8080 -tokens dev/tokens.json -ledger dev/ledger.db -catalog dev/catalog.json -catalog-key dev/catalog-key.pem
    '';
    beadle.exec = ''
      exec ${pkgs.go}/bin/go run ./beadle -guildhall ws://127.0.0.1:8080/node -node n_dev_1 -tokens dev/tokens.json -engine dev/engine.json -catalog-key dev/catalog.pub
    '';
    mock-engine.exec = ''
      # 25ms per token ≈ 40 tok/s: honestly inside the t1 tier band the
      # dev catalog prices mock-8b-q4 at, so the plausibility check
      # judges real numbers in dev — the mock earns its credit instead
      # of being voided for impossible speed.
      exec ${pkgs.go}/bin/go run ./dev/mockengine -addr 127.0.0.1:8081 -model mock-8b-q4 -parallel 2 -token-delay 25ms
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
      description = "golangci-lint — dupl on runtime code (tests excluded), file-length cap on all files (#9); config verified every commit";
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
  };

  # https://devenv.sh/tasks/
  tasks = {
    "inferguild:build".exec = ''
      if [ -f go.mod ]; then
        go build ./...
      else
        echo "inferguild:build — no go.mod at the repo root; nothing to build"
      fi
    '';

    # The §2 device flow, end to end, against scratch processes
    # (issue #20): a scratch guildhall with its own tokens file, a
    # scratch beadle with an empty state dir, and this script as the
    # approving member. Nothing touches the committed dev fixture —
    # Mint writes into whatever -tokens points at, so the lane points
    # it at a temp file. Binaries are built up front and run directly
    # (not `go run` in the background: a go-run wrapper holds the
    # task's output pipe and its kill does not reach the child
    # binary). Run: devenv tasks run inferguild:link-lane
    "inferguild:link-lane".exec = ''
      set -e
      tmp=$(mktemp -d)
      echo '{}' > "$tmp/tokens.json"
      addr=127.0.0.1:8091
      ${pkgs.go}/bin/go build -o "$tmp/guildhall" ./guildhall
      ${pkgs.go}/bin/go build -o "$tmp/beadle" ./beadle
      ${pkgs.go}/bin/go build -o "$tmp/mockengine" ./dev/mockengine
      # A scratch engine config: the lane's node comes up active —
      # linked AND serving — not unhealthy-because-no-engine. The
      # catalog loop (#43) is in the lane too: the guildhall signs
      # the fixture manifest, the beadle pins the public half, and
      # the model loads only after the signature and the shard hash
      # pass (the committed fixture weights, hashed in place of a
      # download).
      ${pkgs.go}/bin/go run ./guildhall catalog keygen -o "$tmp/key.pem" > "$tmp/pub.pem" 2>/dev/null
      cp dev/catalog.json "$tmp/catalog.json"
      cat > "$tmp/engine.json" <<'ENGINE'
      {
        "identity": "mock-engine b0",
        "url": "http://127.0.0.1:8093",
        "models": [
          {"id": "mock-8b-q4", "parallel": 2, "source": "dev/weights/mock-8b-q4.gguf"}
        ]
      }
      ENGINE
      "$tmp/mockengine" -addr 127.0.0.1:8093 -model mock-8b-q4 -parallel 2 &> "$tmp/mockengine.log" &
      me=$!
      "$tmp/guildhall" -addr "$addr" -tokens "$tmp/tokens.json" -catalog "$tmp/catalog.json" -catalog-key "$tmp/key.pem" &> "$tmp/guildhall.log" &
      gh=$!
      cleanup() { kill "''${me:-}" "''${gh:-}" "''${bd:-}" 2>/dev/null || true; }
      trap cleanup EXIT
      up=""
      for _ in $(seq 1 100); do
        grep -q listening "$tmp/guildhall.log" && up=1 && break
        sleep 0.1
      done
      if [ -z "$up" ]; then
        echo "link-lane: the scratch guildhall never came up" >&2
        cat "$tmp/guildhall.log" >&2
        exit 1
      fi
      "$tmp/beadle" -guildhall "ws://$addr/node" -state "$tmp/beadle-state" -engine "$tmp/engine.json" -catalog-key "$tmp/pub.pem" &> "$tmp/beadle.log" &
      bd=$!
      code=""
      for _ in $(seq 1 200); do
        code=$(grep -m1 -oE 'code [A-Z0-9-]+' "$tmp/beadle.log" 2>/dev/null | cut -d' ' -f2 || true)
        [ -n "$code" ] && break
        sleep 0.1
      done
      if [ -z "$code" ]; then
        echo "link-lane: no link code appeared" >&2
        cat "$tmp/beadle.log" "$tmp/guildhall.log" >&2
        exit 1
      fi
      echo "link-lane: beadle displayed code $code; approving as member demo" >&2
      "$tmp/guildhall" link approve "$code" --member demo --addr "$addr"
      ok=""
      for _ in $(seq 1 200); do
        grep -q "guildhall connected" "$tmp/beadle.log" && ok=1 && break
        sleep 0.1
      done
      if [ -z "$ok" ]; then
        echo "link-lane: the beadle never authenticated after the grant" >&2
        cat "$tmp/beadle.log" "$tmp/guildhall.log" >&2
        exit 1
      fi
      echo "link-lane: linked, granted, authenticated — the flow works" >&2
      echo "tokens file after the grant:" >&2
      cat "$tmp/tokens.json" >&2
      echo "guildhall log (the registry's view):" >&2
      cat "$tmp/guildhall.log" >&2
    '';

    # The Book of Rates end to end (issue #42): scripts/catalog-lane.sh
    # builds the real binaries and runs the catalog's whole story —
    # keygen, boot with -catalog/-catalog-key, catalog.update on
    # connect, a chat request served through the stack, and an edit
    # to the catalog file republished to the connected beadle
    # without a restart. Nothing touches the committed dev fixture:
    # the lane works in a temp dir with its own minted key. Run:
    # devenv tasks run inferguild:catalog-lane
    "inferguild:catalog-lane".exec = ''
      ${pkgs.bash}/bin/bash scripts/catalog-lane.sh
    '';

    "inferguild:fmt".exec = ''
      # Prune (don't filter) trees we must never touch: .devenv, .git,
      # and .worktrees — in-flight worktrees hold other branches' files
      # and gofmt -w would rewrite them (review finding #1).
      mapfile -t go_files < <(find . \
        \( -name .devenv -o -name .git -o -name .worktrees \) -prune \
        -o -name '*.go' -print)
      if [ ''${#go_files[@]} -gt 0 ]; then
        ${pkgs.go}/bin/gofmt -l -w "''${go_files[@]}"
      else
        echo "inferguild:fmt — no .go files found; nothing to format"
      fi
    '';
  };

  # https://devenv.sh/basics/
  # The banner goes to stderr on purpose: `devenv shell -- <cmd>`
  # must keep stdout clean for the command itself, or anything that
  # captures it (the CI gofmt gate) captures the banner too — that
  # was review finding #1 / a real red CI run on PR #5.
  enterShell = ''
    echo "inferguild devenv — the phase-0 inner loop" >&2
    echo "  devenv up     # guildhall (ws /node + http /v1/chat/completions) + beadle + mock-engine (http://127.0.0.1:8081)" >&2
    echo "  curl -N http://127.0.0.1:8080/v1/chat/completions -H 'content-type: application/json' -d '{\"model\":\"mock-8b-q4\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hello guild\"}]}'  # the spike's first request" >&2
    echo "  devenv tasks run     # inferguild:build, inferguild:fmt, inferguild:link-lane, inferguild:catalog-lane" >&2
  '';

  # https://devenv.sh/tests/
  enterTest = ''
    go version
  '';
}
