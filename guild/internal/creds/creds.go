// Package creds is the daemon's stored node identity: the node_id
// and token `guild attach` mints (PROTOCOL.md §2), kept in one
// 0600 file under the state directory — a bearer secret at rest.
// It implements dial.Credentials; the dialer owns the flow, this
// package owns the bytes.
package creds

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"

	"github.com/mcdonc/inferguild/internal/atomicfile"
)

// nodeFile is the file's whole shape: node.json.
type nodeFile struct {
	NodeID string `json:"node_id"`
	Token  string `json:"token"`
}

// File is dial.Credentials over one file. Methods are safe for
// concurrent use (the dialer's session goroutine saves, Run's
// goroutine reads for logs); Current re-reads the file — small, and
// a file that stopped parsing authenticates nothing rather than a
// stale identity.
type File struct {
	path string
	mu   sync.Mutex
}

// Open returns the credentials at path. A missing file is not an
// error: it is a node whose identity is still pending attach. A file that
// exists but does not parse fails here — a corrupt identity should
// fail the daemon at startup, not at the first hello.
func Open(path string) (*File, error) {
	f := &File{path: path}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return f, nil
		}
		return nil, fmt.Errorf("creds: %s: %w", path, err)
	}
	if _, err := load(f.path); err != nil {
		return nil, err
	}
	return f, nil
}

// Current implements dial.Credentials: the stored identity, or
// ok=false when the file is missing, unreadable, or half-empty —
// the identity is pending attach; warn, do not hello.
func (f *File) Current() (string, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := load(f.path)
	if err != nil {
		return "", "", false
	}
	return n.NodeID, n.Token, true
}

// Save implements dial.Credentials: store the granted identity,
// atomically, 0600. The previous identity — a spent token — is
// replaced.
func (f *File) Save(nodeID, token string) error {
	if nodeID == "" || token == "" {
		return fmt.Errorf(
			"creds: an identity needs a node id and a token, not empty strings",
		)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := json.MarshalIndent(
		nodeFile{NodeID: nodeID, Token: token},
		"",
		"  ",
	)
	if err != nil {
		return fmt.Errorf("creds: encode %s: %w", f.path, err)
	}
	b = append(b, '\n')
	if err := atomicfile.Write(f.path, b); err != nil {
		return fmt.Errorf("creds: write %s: %w", f.path, err)
	}
	return nil
}

// SaveNew writes a fresh node identity to path, atomically, 0600 —
// `guild attach`'s writer (#242). The dialer's own Save is the
// granted-identity writer; this one serves the command that mints
// before any daemon runs, so it is a package function, not a File
// method. An existing identity is replaced: a re-attach mints a
// fresh secret.
func SaveNew(path, nodeID, token string) error {
	if nodeID == "" || token == "" {
		return fmt.Errorf(
			"creds: an identity needs a node id and a token, not empty strings")
	}
	b, err := json.MarshalIndent(
		nodeFile{NodeID: nodeID, Token: token},
		"",
		"  ",
	)
	if err != nil {
		return fmt.Errorf("creds: encode %s: %w", path, err)
	}
	b = append(b, '\n')
	if err := atomicfile.Write(path, b); err != nil {
		return fmt.Errorf("creds: write %s: %w", path, err)
	}
	return nil
}

// Clear implements dial.Credentials: remove the stored identity. A
// missing file clears fine — the goal is "no identity", and Clear
// runs after the guildhall already rejected the token.
func (f *File) Clear() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("creds: remove %s: %w", f.path, err)
	}
	return nil
}

// load reads and validates the file: a node id and a token, both
// non-empty — half an identity would hello as nobody.
func load(path string) (nodeFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nodeFile{}, fmt.Errorf("creds: read %s: %w", path, err)
	}
	var n nodeFile
	if err := json.Unmarshal(b, &n); err != nil {
		return nodeFile{}, fmt.Errorf("creds: parse %s: %w", path, err)
	}
	if n.NodeID == "" || n.Token == "" {
		return nodeFile{}, fmt.Errorf("creds: %s: empty node id or token", path)
	}
	return n, nil
}
