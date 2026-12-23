// The daemon's credential mode resolution (#157's serving scope):
// one place decides between the manual pair and the state-dir
// identity, and owns the state dir's mode contract (#184).

package main

import (
	"fmt"
	"os"
	"path/filepath"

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
		// 0755 is the contract, not a default (#184): catalog.json
		// in the dir is 0644 public data any local user reads, so
		// the dir must not gate it. MkdirAll's mode is umask-
		// filtered and skipped for an existing dir — an operator's
		// 027 umask or an old binary's 0700 would keep the catalog
		// gated — so the Chmod enforces the mode on every start.
		// The module path has the same semantics: systemd applies
		// StateDirectoryMode unconditionally. Secrets stay 0600 at
		// the file level; traversal is not a read.
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			return "", nil, fmt.Errorf("state dir: %w", err)
		}
		if err := os.Chmod(stateDir, 0o755); err != nil {
			return "", nil, fmt.Errorf("state dir mode: %w", err)
		}
		ident, err := creds.Open(filepath.Join(stateDir, "node.json"))
		if err != nil {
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
