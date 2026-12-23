// The daemon's credential mode resolution (#157's serving scope):
// one place decides between the manual pair and the state-dir
// identity. The state dir is the operator's (#248): the daemon
// creates nothing and forces no mode onto it.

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

// resolveIdentity picks the credential mode, exactly one: the manual
// pair (--node/--tokens, the phase-0 paste) or the state-dir
// identity (--state, whose node.json `guild attach` mints, #242).
// For the manual pair it returns the token and nil Credentials —
// main hands the pair to dial.Config directly, so dial.New builds
// the exempt Static and the auth_failed-clearing branch never sees
// it (review finding #1). For the state-dir mode it returns the
// stored identity, whose Current()==false is a startup refusal: the
// device flow that once mended it is retired (#242), and the
// dialer's handshake names the fix.
func resolveIdentity(
	nodeID, tokensPath, stateDir string,
) (token string, stored dial.Credentials, err error) {
	manual := nodeID != "" || tokensPath != ""
	switch {
	case manual && stateDir != "":
		return "", nil, &usageError{fmt.Errorf(
			"--node/--tokens (manual) and --state are separate " +
				"modes; pick one",
		)}
	case manual:
		if nodeID == "" || tokensPath == "" {
			return "", nil, &usageError{fmt.Errorf(
				"--node and --tokens go together (phase-0 manual minting)",
			)}
		}
		token, err := loadToken(tokensPath, nodeID)
		if err != nil {
			return "", nil, err
		}
		return token, nil, nil
	case stateDir != "":
		// The daemon creates nothing and forces no mode (#248). The
		// old self-heal — MkdirAll, plus a Chmod back to 0755 on
		// every start (#184's contract) — required the service user
		// to own the dir, the exact ownership tangle #248 removes:
		// a daemon that does not own the dir got EPERM here and
		// refused to boot. The dir's mode is the operator's choice;
		// #184 is advisory now. An open dir lets `guild catalog`
		// read the 0644 snapshot as any local user; a private one
		// does not, and that is fine on a single-user node. Secrets
		// stay 0600 at the file level either way.
		//
		// A missing dir is a loud refusal, not a degraded boot:
		// without it the daemon could bind no guild.sock and persist
		// no catalog.json, and the empty identity would retry a
		// hello that can never pass. The mending act is `guild
		// attach` (or a plain mkdir) by whoever owns the dir.
		info, err := os.Stat(stateDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", nil, fmt.Errorf("state dir: %w — run "+
					"`guild attach` first, or create the directory "+
					"(upgrading an older node? its state was at "+
					"/var/lib/inferguild — pass --state there, or move "+
					"the files over)", err)
			}
			return "", nil, fmt.Errorf("state dir: %w", err)
		}
		if !info.IsDir() {
			return "", nil, fmt.Errorf(
				"state dir: %s is not a directory", stateDir)
		}
		// Writability, not existence, is what serving needs. The
		// old chmod turned an unwritable dir into an EPERM at boot;
		// the probe keeps that loudness without the mode
		// enforcement — a dir the daemon cannot write into fails
		// here, naming the fix, instead of degrading (no socket, no
		// persisted catalog) and retrying a hello forever.
		// posixWOK is POSIX's write-access mode: Go 1.27 dropped
		// syscall's mode constants, and the value is fixed by the
		// interface (faccessat/at-fdcwd semantics), not the platform.
		const posixWOK = 0x2
		if err := syscall.Access(stateDir, posixWOK); err != nil {
			return "", nil, fmt.Errorf("state dir: %s: not writable "+
				"by this user (%w) — chown it to the daemon's user, "+
				"or run `guild attach` as them", stateDir, err)
		}
		ident, err := creds.Open(filepath.Join(stateDir, "node.json"))
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				// The exact shape #248 was filed against: node.json
				// left root-owned by a sudo attach.
				return "", nil, fmt.Errorf("%w — node.json must "+
					"be readable by the user running the daemon: "+
					"chown it to them, or re-run `guild attach` as "+
					"that user", err)
			}
			return "", nil, err
		}
		return "", ident, nil
	default:
		return "", nil, &usageError{fmt.Errorf(
			"requires --node and --tokens (manual, phase-0) or --state " +
				"(the attach command's state dir)",
		)}
	}
}
