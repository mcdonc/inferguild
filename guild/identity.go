// The daemon's credential resolution (#157's serving scope): one
// place, one mode — the state dir's node.json, which `guild attach`
// mints (#242, #250). The state dir is the operator's (#248): the
// daemon creates it when missing and forces no mode onto it.

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/mcdonc/inferguild/guild/internal/dial"
)

// resolveIdentity resolves the daemon's credential: the state dir's
// node.json (#250) — attach is the one minting act, the state dir
// the one credential home.
//
// A missing dir is created (and only a missing dir): the unit
// starts before the operator's first attach runs, and a crash loop
// is not a first-run experience. The mode is umask-filtered — the
// module's UMask=0077 yields 0700, a member's umask 022 yields
// 0755 — so creation enforces nothing on anyone. What #249 dropped
// stays dropped: no Chmod, ever; the dir's mode is the operator's.
// #184 is advisory: an open dir lets `guild catalog` read the 0644
// snapshot as any local user; a private one does not, and that is
// fine on a single-user node. Secrets stay 0600 at the file level.
//
// A dir that exists but is not writable is a loud refusal naming
// the fix: without writability the daemon could bind no guild.sock
// and persist no catalog.json, and the empty identity would retry a
// hello that can never pass. The mending act for that shape is a
// chown or a re-attach by whoever owns the dir. (The module's
// hardened namespace cannot run this mkdir at all — ProtectSystem
// leaves the tree read-only inside it — so the module's activation
// script creates the dir first; this creation is the bare-run
// convenience.)
func resolveIdentity(stateDir string) (dial.Credentials, error) {
	info, err := os.Stat(stateDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("state dir: %w", err)
		}
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			return nil, fmt.Errorf("state dir: %w", err)
		}
	} else if !info.IsDir() {
		return nil, fmt.Errorf(
			"state dir: %s is not a directory", stateDir)
	}
	// Writability, not existence, is what serving needs. The old
	// chmod turned an unwritable dir into an EPERM at boot; the
	// probe keeps that loudness without the mode enforcement — a
	// dir the daemon cannot write into fails here, naming the fix,
	// instead of degrading (no socket, no persisted catalog) and
	// retrying a hello forever. posixWOK is POSIX's write-access
	// mode: Go 1.27 dropped syscall's mode constants, and the value
	// is fixed by the interface (faccessat/at-fdcwd semantics), not
	// the platform.
	const posixWOK = 0x2
	if err := syscall.Access(stateDir, posixWOK); err != nil {
		return nil, fmt.Errorf("state dir: %s: not writable "+
			"by this user (%w) — chown it to the daemon's user, "+
			"or run `guild attach` as them", stateDir, err)
	}
	ident, err := creds.Open(filepath.Join(stateDir, "node.json"))
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			// The exact shape #248 was filed against: node.json
			// left root-owned by a sudo attach.
			return nil, fmt.Errorf("%w — node.json must "+
				"be readable by the user running the daemon: "+
				"chown it to them, or re-run `guild attach` as "+
				"that user", err)
		}
		return nil, err
	}
	return ident, nil
}
