// Package identity is the guildhall's node-credential persistence:
// which nodes may dial (node_id → token, what hello authenticates
// against) and which member each node is bound to (what link.granted
// records, the input to the posting path's credit leg and its
// self-dealing denial, #35).
// It is the store seam behind PROTOCOL.md §2: the phase-0 tokens
// file is one implementation, the ledger's members table a later one.
package identity

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/lockfile"
)

// Store is the guildhall's node identity persistence. All methods
// must be safe for concurrent use. Lookup treats an empty token as
// absent: an empty secret would authenticate nothing (the
// tokens-file loader's rule, kept here for every store).
type Store interface {
	// Lookup returns the node's stored credential value and its
	// member ("" when the node is not bound). The value is the
	// token's fingerprint in the ledger store (#244) and the
	// plaintext in the phase-0 compat view; callers authenticate a
	// presented token with Matches, never by reading this back as a
	// secret. ok is false when the node is unknown or its stored
	// value is empty. err answers only a store that would not
	// answer (#412): an auth gate refuses the fault like an unknown
	// (fail closed), and an ownership check answers the fault its
	// 500 instead of a 404 for a node that may still be bound.
	Lookup(
		ctx context.Context, nodeID string,
	) (token, member string, ok bool, err error)
	// Mint records a node's credential — link.granted's persistent
	// half. Re-minting an existing node replaces its token (a
	// re-linked node gets a fresh secret).
	Mint(ctx context.Context, nodeID, token string) error
	// Bind records which member a node belongs to.
	Bind(ctx context.Context, nodeID, member string) error
	// Revoke removes a node's credential; the node's next hello
	// auth-fails. An unknown node revoking is an error — the
	// operator's typo should not succeed silently.
	Revoke(ctx context.Context, nodeID string) error
	// RevokeMember removes every node bound to member and returns
	// the count (#186). Zero is a normal answer — a member without
	// linked nodes — not an error. Nodes recorded in the phase-0
	// flat shape carry no member, so a sweep cannot name them: they
	// stay, and only a by-node Revoke kills them.
	RevokeMember(ctx context.Context, member string) (int, error)
	// List returns every stored node with its member binding, sorted
	// by node id — the account surface's inventory of a member's
	// linked nodes (#55). Tokens never appear here.
	List(ctx context.Context) ([]Binding, error)
}

// Binding names one stored node and the member it belongs to
// (empty when unbound). The List read's shape — the account
// surfaces filter it by member; no credential material is carried.
type Binding struct {
	NodeID string
	Member string
}

// Fingerprint is a node token's storage form: SHA-256, hex. The
// ledger's node_tokens table holds the digest, not the plaintext
// (#244), so a read of the database yields no usable credential.
// No salt — the tokens are 160 bits of CSPRNG output, and a salt
// would buy nothing against a leak that cannot guess them anyway.
func Fingerprint(presented string) string {
	sum := sha256.Sum256([]byte(presented))
	return hex.EncodeToString(sum[:])
}

// IsFingerprint reports whether s is a Fingerprint's storage form:
// 64 lowercase hex characters. A node token is `ntok_` plus 40 hex
// characters, so it can never take this shape — the predicate tells
// a stored digest from a stored plaintext. Uppercase hex is not the
// form Fingerprint emits, so it does not count.
func IsFingerprint(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range []byte(s) {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

// Matches reports whether a presented node token matches the
// store's value for it. The shape of the stored value decides the
// compare, so a leaked digest is not a credential:
//
//   - A stored fingerprint (the ledger store, #244) is beaten only
//     by the token it pins — Fingerprint(presented) == stored. The
//     stored value itself does not authenticate: the fingerprint of
//     a fingerprint is not it, so an attacker who reads the database
//     gains nothing to present.
//   - A stored plaintext — the phase-0 compat view (Map) and the
//     legacy File store — is compared directly: presented == stored.
//     The compat view is never persisted; File holds its plaintext
//     on disk the way the phase-0 tokens file did. Neither is the
//     ledger, so neither carries the leak the fingerprint form
//     exists to close.
//
// The branch keys on the stored value, which a caller never
// controls, and each compare is constant-time. An empty presented
// token or an empty stored value authenticates nobody (the stores'
// rule).
//
// A stored 64-hex value is treated as a fingerprint even if a hand
// edit placed it there as plaintext. Minted tokens (`ntok_` plus 40
// hex) can never take that shape, and the boot migration uses the
// same gate, so the compare and the migration cannot disagree.
func Matches(presented, stored string) bool {
	if presented == "" || stored == "" {
		return false
	}
	if IsFingerprint(stored) {
		return subtle.ConstantTimeCompare(
			[]byte(Fingerprint(presented)), []byte(stored)) == 1
	}
	return subtle.ConstantTimeCompare(
		[]byte(presented), []byte(stored)) == 1
}

// entry is one node's stored credential.
type entry struct {
	Token  string `json:"token"`
	Member string `json:"member,omitempty"`
}

// Map is the in-memory Store: a working store for tests and the dev
// loop without a file. NewMap copies m — the caller keeps its copy
// and the store keeps its own; Mint and Bind mutate only the store's
// view. The zero value is an empty store that authenticates nobody.
type Map struct {
	mu sync.RWMutex
	m  map[string]entry
}

// NewMap builds a Map over a node_id → token map (the phase-0
// manual-minting shape). A nil map authenticates nobody.
func NewMap(m map[string]string) *Map {
	out := make(map[string]entry, len(m))
	for id, token := range m {
		out[id] = entry{Token: token}
	}
	return &Map{m: out}
}

// Lookup implements Store. The map holds no store that can fault:
// err stays nil (#412).
func (s *Map) Lookup(
	ctx context.Context, nodeID string,
) (string, string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.m[nodeID]
	if !ok || e.Token == "" {
		return "", "", false, nil
	}
	return e.Token, e.Member, true, nil
}

// Mint implements Store.
func (s *Map) Mint(ctx context.Context, nodeID, token string) error {
	if nodeID == "" || token == "" {
		return fmt.Errorf(
			"identity: mint needs a node id and a token, not empty strings",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]entry)
	}
	e := s.m[nodeID] // preserve an existing member binding across re-mint
	e.Token = token
	s.m[nodeID] = e
	return nil
}

// Bind implements Store. An unknown node is an error, symmetric
// with Revoke: binding a node that was never minted would create a
// tokenless entry — and in the file store that entry poisons the
// file's shape for the next startup (review finding #2's scenario;
// the file-backed Bind carries the same rule).
func (s *Map) Bind(ctx context.Context, nodeID, member string) error {
	if nodeID == "" {
		return fmt.Errorf("identity: bind needs a node id, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[nodeID]; !ok {
		return fmt.Errorf("identity: no node %q to bind", nodeID)
	}
	e := s.m[nodeID]
	e.Member = member
	s.m[nodeID] = e
	return nil
}

// Revoke implements Store.
func (s *Map) Revoke(ctx context.Context, nodeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[nodeID]; !ok {
		return fmt.Errorf("identity: no node %q to revoke", nodeID)
	}
	delete(s.m, nodeID)
	return nil
}

// RevokeMember implements Store.
func (s *Map) RevokeMember(ctx context.Context, member string) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("identity: revoke needs a member, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, e := range s.m {
		if e.Member == member {
			delete(s.m, id)
			n++
		}
	}
	return n, nil
}

// List implements Store.
func (s *Map) List(ctx context.Context) ([]Binding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Binding, 0, len(s.m))
	for id, e := range s.m {
		out = append(out, Binding{NodeID: id, Member: e.Member})
	}
	slices.SortFunc(
		out,
		func(a, b Binding) int { return cmp.Compare(a.NodeID, b.NodeID) },
	)
	return out, nil
}

// File is the file-backed Store: the tokens file's phase-0 shape
// (a flat JSON object of node_id → token — dev/node-tokens.json, the
// fixture the dev loop reads) extended with per-node member
// bindings. Reads accept both shapes: flat string values (no
// member) and entry objects (token + member). Writes always use the
// entry-object shape, written 0600 — the file holds bearer secrets —
// and atomically (a temp file renamed into place).
//
// Every operation re-reads the file: an operator's hand edit —
// revocation by deleting a line — takes effect at the next hello
// without a restart. The mutex serializes this process's
// read-modify-write cycles, and every write also takes the file's
// lockfile exclusive lock (#186): the tokens file has two writers
// now — the hall (link.granted mints, over HTTP) and the founder's
// `guildhall member disable` (a local file operation) — and the
// fence keeps a concurrent mint and sweep from loading, modifying,
// and saving over each other.
type File struct {
	path string
	mu   sync.Mutex
}

// OpenFile opens the store at path, validating that the file exists
// and parses (both shapes) — a bad tokens file should fail the
// guildhall at startup, not at the first hello.
func OpenFile(path string) (*File, error) {
	if _, err := load(path); err != nil {
		return nil, err
	}
	return &File{path: path}, nil
}

// Lookup implements Store. A file that stopped parsing answers the
// fault as err: an auth gate refuses it like an unknown (fail
// closed), and an ownership check answers the fault its 500
// instead of a 404 for a node that may still be bound (#412).
func (s *File) Lookup(
	ctx context.Context, nodeID string,
) (string, string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := load(s.path)
	if err != nil {
		// A store that stopped parsing mid-run authenticates
		// nobody: fail closed, and let the operator see the broken
		// file through the startup log's cousin — the auth failures.
		return "", "", false, err
	}
	e, ok := m[nodeID]
	if !ok || e.Token == "" {
		return "", "", false, nil
	}
	return e.Token, e.Member, true, nil
}

// Mint implements Store.
func (s *File) Mint(ctx context.Context, nodeID, token string) error {
	if nodeID == "" || token == "" {
		return fmt.Errorf(
			"identity: mint needs a node id and a token, not empty strings",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The file's exclusive lock fences the CLI's member-disable
	// sweep (#186) — the second writer this file has had since the
	// approve surface went through HTTP. Without the fence, a
	// concurrent mint and sweep could load-modify-save over each
	// other and lose one side's write.
	var mintErr error
	lockErr := lockfile.Exclusive(s.path, func() error {
		m, err := load(s.path)
		if err != nil {
			return err
		}
		e := m[nodeID] // preserve an existing member binding across re-mint
		e.Token = token
		m[nodeID] = e
		mintErr = save(s.path, m)
		return mintErr
	})
	if lockErr != nil {
		return lockErr
	}
	return mintErr
}

// Bind implements Store. Unknown node is an error — see Map.Bind's
// comment (finding #2): no ghost entries on disk.
func (s *File) Bind(ctx context.Context, nodeID, member string) error {
	if nodeID == "" {
		return fmt.Errorf("identity: bind needs a node id, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var bindErr error
	lockErr := lockfile.Exclusive(s.path, func() error {
		m, err := load(s.path)
		if err != nil {
			return err
		}
		if _, ok := m[nodeID]; !ok {
			return fmt.Errorf("identity: no node %q to bind", nodeID)
		}
		e := m[nodeID]
		e.Member = member
		m[nodeID] = e
		bindErr = save(s.path, m)
		return bindErr
	})
	if lockErr != nil {
		return lockErr
	}
	return bindErr
}

// Revoke implements Store.
func (s *File) Revoke(ctx context.Context, nodeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var revErr error
	lockErr := lockfile.Exclusive(s.path, func() error {
		m, err := load(s.path)
		if err != nil {
			return err
		}
		if _, ok := m[nodeID]; !ok {
			return fmt.Errorf("identity: no node %q to revoke", nodeID)
		}
		delete(m, nodeID)
		revErr = save(s.path, m)
		return revErr
	})
	if lockErr != nil {
		return lockErr
	}
	return revErr
}

// RevokeMember implements Store. The file's exclusive lock fences
// the second writer (#186): the CLI's disable sweep against the
// hall's link-granted mints. A flat-shape entry has no member to
// match and stays.
func (s *File) RevokeMember(ctx context.Context, member string) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("identity: revoke needs a member, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	err := lockfile.Exclusive(s.path, func() error {
		m, err := load(s.path)
		if err != nil {
			return err
		}
		for id, e := range m {
			if e.Member == member {
				delete(m, id)
				n++
			}
		}
		if n > 0 {
			return save(s.path, m)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// List implements Store. A file that stopped parsing lists nobody:
// the account surfaces read an empty node list rather than a
// partial one, and the auth failures in the log name the broken
// file (the Lookup rule, kept here).
func (s *File) List(ctx context.Context) ([]Binding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := load(s.path)
	if err != nil {
		return nil, err
	}
	out := make([]Binding, 0, len(m))
	for id, e := range m {
		out = append(out, Binding{NodeID: id, Member: e.Member})
	}
	slices.SortFunc(
		out,
		func(a, b Binding) int { return cmp.Compare(a.NodeID, b.NodeID) },
	)
	return out, nil
}

func load(path string) (map[string]entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("identity: read %s: %w", path, err)
	}
	var flat map[string]string
	if err := json.Unmarshal(b, &flat); err == nil {
		return validateFlat(flat)
	}
	var rich map[string]entry
	if err := json.Unmarshal(b, &rich); err != nil {
		return nil, fmt.Errorf(
			"identity: parse %s: not a tokens file: %w",
			path,
			err,
		)
	}
	for id, e := range rich {
		if id == "" || e.Token == "" {
			return nil, fmt.Errorf("identity: %s: empty node id or token", path)
		}
	}
	return rich, nil
}

func validateFlat(flat map[string]string) (map[string]entry, error) {
	out := make(map[string]entry, len(flat))
	for id, token := range flat {
		if id == "" || token == "" {
			return nil, fmt.Errorf("identity: empty node id or token")
		}
		out[id] = entry{Token: token}
	}
	return out, nil
}

// save writes the store atomically through internal/atomicfile
// (0600 for a fresh store — the file holds bearer secrets; a crash
// mid-write leaves the old file, never a half-written one). An
// existing store keeps its mode: a shared-store deployment runs
// the stores group-accessible (the NixOS module's operatorUsers,
// #174), and a rename that stamped 0600 would lock the daemon out
// of the file until the next boot.
func save(path string, m map[string]entry) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("identity: encode %s: %w", path, err)
	}
	b = append(b, '\n')
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := atomicfile.WriteMode(path, b, mode); err != nil {
		return fmt.Errorf("identity: write %s: %w", path, err)
	}
	return nil
}
