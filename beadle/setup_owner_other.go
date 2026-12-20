//go:build !linux && !darwin

package main

// fileOwner on platforms the beadle does not ship for: no owner
// knowledge, so writeOwned skips the chown and the file lands with
// the writer's own. The guild serves linux/amd64, linux/arm64, and
// darwin/arm64 (#107); this stub exists so the tree still compiles
// elsewhere, the same posture as corelimit_other.go.
func fileOwner(path string) (int, int) {
	return -1, -1
}
