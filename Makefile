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
	go build -ldflags "$(LDFLAGS)" -o bin/beadle ./beadle
	go build -ldflags "$(LDFLAGS)" -o bin/guildhall ./guildhall
