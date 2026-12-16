//go:build linux

package engine

import "syscall"

// sysProcAttr isolates the engine child in its own process group and
// asks Linux to SIGKILL it if the beadle itself dies — the hard-kill
// path no Go cleanup can cover (Pdeathsig is Linux-only; the other
// platforms rely on the graceful shutdown kill and the service
// manager's own process tracking).
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
