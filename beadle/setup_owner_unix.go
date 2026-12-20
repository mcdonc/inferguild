//go:build linux || darwin

package main

import (
	"os"
	"syscall"
)

// fileOwner returns the unix owner of path itself, else of its
// directory, else -1s (nothing known). The write verb keeps the
// config owned by the daemon's user (setup_write.go).
func fileOwner(path string) (int, int) {
	for _, p := range []string{path, dirOfPath(path)} {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			return int(sys.Uid), int(sys.Gid)
		}
	}
	return -1, -1
}

// dirOfPath is path's directory; a bare name means the current
// directory.
func dirOfPath(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			if i == 0 {
				return "/"
			}
			return path[:i]
		}
	}
	return "."
}
