//go:build linux

package engine

import "syscall"

// sysProcAttr isolates the engine child in its own process group and
// asks Linux to SIGKILL it if the beadle itself dies — the hard-kill
// path no Go cleanup can cover. Pdeathsig caveat: the kernel fires
// it when the creating *thread* exits, and the Go runtime may retire
// that thread while the beadle lives — which takes a healthy engine
// down. The restart loop absorbs that (one crash, one backoff); the
// alternative, no Pdeathsig, orphans the engine on every hard beadle
// kill. Non-Linux platforms fall back to the graceful shutdown kill
// and the service manager's own process tracking.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
