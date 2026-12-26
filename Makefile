# inferguild build entry point (issue #2).
#
# Version stamping: -ldflags "-X main.version=..." into both binaries'
# main.version vars. Run inside the devenv shell (the pinned Go
# toolchain); `go build ./...` (scripts/build.sh, the CI build step)
# checks compilation but discards binaries — this target is the one
# that produces stamped ones.

# git describe: exact tag, or short SHA when untagged, "dev" outside
# a git checkout. Export VERSION to override.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Lazy (=, not :=) so git describe runs only when a build actually
# uses LDFLAGS, not on every make invocation.
LDFLAGS = -X main.version=$(VERSION)

.PHONY: build
build:
	go build -ldflags "$(LDFLAGS)" -o bin/guild ./guild
	go build -ldflags "$(LDFLAGS)" -o bin/guildhall ./guildhall

# The restore drill (issue #56): seed a store, snapshot it, restore
# it into an empty dir, replay-check the numbers, and serve the
# account surface from the restored store. The same test CI runs
# (`go test ./...`); this target runs it by hand, so an operator can
# prove a backup before trusting it.
.PHONY: restore-drill
restore-drill:
	go test ./guildhall -run TestRestoreDrill -count=1 -v

# The migration drill (issue #363): the restore drill's pattern
# applied one schema version at a time across the whole migration
# catalog — seed the version's data, restore the snapshot (the
# copy's migrations land at Restore's open), replay-check the
# numbers. Proves an old ledger's rows survive every upgrade.
.PHONY: migration-drill
migration-drill:
	go test ./internal/ledger -run TestMigrationDrill -count=1 -v
