// Package membertoken is the guildhall's client-credential persistence
// (issue #53): which member a Bearer token names — the account root.
// It authenticates the member's acts through the member API (#157):
// links, address, API keys, the tab. It stopped opening the
// OpenAI-facing surface with #133, which gave the apps their own
// API keys (internal/apikey); the prefix is the split — a mt_
// token never answers /v1, an st_ key never signs in, and after
// #228's clean prefix cutover an st_ key authenticates nowhere.
// second store beside internal/identity (the node tokens #20's dials
// authenticate with): credential kinds and files stay one-to-one,
// no cross-use — a node token never opens a client surface and a
// member token never dials /node.
//
// A token is an opaque random string (mt_ + 32 random bytes, hex). The
// file holds only the key's SHA-256 hash — never the key itself —
// so a read of the file (backup leak, curious operator) yields no
// usable credential. High-entropy tokens need no salt; the hash is
// the whole storage story. The plaintext is printed once at issue
// and lives only in the member's client config.
//
// Every lookup re-reads the file, the same discipline identity.File
// holds: a revocation — the CLI's, or the operator's hand edit that
// deletes a line — takes effect at the next request with no restart
// and no cache to go stale. A file that stopped parsing
// authenticates nobody (fail closed).
package membertoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/lockfile"
)

// Prefix begins every member token: recognizable in a config file,
// a log line pasted by mistake, or a secret-scanning pass — and
// useless without its random half.
const Prefix = "mt_"

// entry is one key's stored shape, keyed by the key's SHA-256 hex.
type entry struct {
	Member string `json:"member"`
	Issued string `json:"issued,omitempty"` // RFC 3339, set at issue; audit only
}

// Store is the member-token store surface the hall drives: issue,
// lookup, revoke, sweep. The file store and the ledger-backed
// store in internal/credstore both implement it (#232).
type Store interface {
	Issue(ctx context.Context, member string) (string, error)
	Lookup(ctx context.Context, presented string) (string, bool)
	Revoke(ctx context.Context, presented string) error
	RevokeMember(ctx context.Context, member string) (int, error)
}

// Mint mints a member token and its storage hash without touching
// a store: the ledger-backed store mints through it and inserts
// the hash in the same transaction as everything the act touches
// (#232).
func Mint(member string) (token, hashHex string, err error) {
	return generate(member)
}

// Map is the in-memory store: tests and the dev loop without a
// file. NewMap copies m — the caller keeps its copy, the store its
// own. The zero value is an empty store that authenticates nobody.
type Map struct {
	mu  sync.RWMutex
	m   map[string]entry // sha256 hex → entry
	now func() time.Time // issue clock; nil means time.Now
}

// NewMap builds a Map over a hash → member map (the shape the file
// stores). A nil map authenticates nobody.
func NewMap(m map[string]string, opts ...Option) *Map {
	out := make(map[string]entry, len(m))
	for h, member := range m {
		out[h] = entry{Member: member}
	}
	return &Map{m: out, now: applyConfig(opts).now}
}

// Issue mints a key for member and records its hash. The plaintext
// is returned once — nothing in the store can reproduce it.
func (s *Map) Issue(ctx context.Context, member string) (string, error) {
	key, h, err := generate(member)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]entry)
	}
	s.m[h] = entry{Member: member, Issued: issuedBy(s.now)}
	return key, nil
}

// Lookup resolves one presented key to its member. ok is false for
// an unknown, revoked, or empty key — every failure is the same
// failure, and the caller answers every one of them with the same
// 401 (no oracle).
func (s *Map) Lookup(ctx context.Context, presented string) (string, bool) {
	if presented == "" {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.m[Fingerprint(presented)]
	if !ok || e.Member == "" {
		return "", false
	}
	return e.Member, true
}

// Revoke deletes a key by its plaintext. An unknown key is an
// error — the operator's typo should not succeed silently
// (identity.Store's rule, kept here).
func (s *Map) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("membertoken: revoke needs a key, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := Fingerprint(presented)
	if _, ok := s.m[h]; !ok {
		return fmt.Errorf("membertoken: no such key to revoke")
	}
	delete(s.m, h)
	return nil
}

// RevokeMember deletes every key bound to member and returns the
// count (#186). Zero is a normal answer — the disable sweep wants
// one honest number per store — not an error.
func (s *Map) RevokeMember(ctx context.Context, member string) (int, error) {
	if member == "" {
		return 0, fmt.Errorf(
			"membertoken: revoke needs a member, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for h, e := range s.m {
		if e.Member == member {
			delete(s.m, h)
			n++
		}
	}
	return n, nil
}

// File is the file-backed store: a JSON object of sha256 hex →
// {member, issued}, written 0600 (the hashes are not secrets, the
// members they name are — and the shape stays uniform with the
// tokens file, whose bearer entries share the discipline) and
// atomically, through internal/atomicfile.
//
// Every operation re-reads the file: the CLI mints and revokes
// out-of-band, and the running guildhall sees each change at the
// next request. The file has had two writers since #157 — the CLI
// and the hall's redemption route — so every write takes
// internal/lockfile's exclusive lock and a concurrent mint is
// never lost.
type File struct {
	path string
	mu   sync.Mutex
	now  func() time.Time // issue clock; nil means time.Now
}

// OpenFile opens the store at path, validating that the file exists
// and parses — a bad keys file fails the guildhall at startup, not
// at the first request (identity.OpenFile's rule, kept here).
func OpenFile(path string, opts ...Option) (*File, error) {
	if _, err := load(path); err != nil {
		return nil, err
	}
	return &File{path: path, now: applyConfig(opts).now}, nil
}

// CreateFile opens the store at path, creating an empty file when
// none exists — the CLI's issue path: the first key mints the file.
// An existing file must still parse. The server never uses this: an
// authed guildhall names an existing store or fails at boot (a
// typo'd path must not boot into a guildhall that authenticates
// nobody).
func CreateFile(path string, opts ...Option) (*File, error) {
	// The first-ever creation takes the same lock as every other
	// write (delta review, PR #159): an empty-store save racing a
	// concurrent mint would wipe the winner's credential.
	var created *File
	err := lockfile.Exclusive(path, func() error {
		if _, serr := os.Stat(path); errors.Is(serr, os.ErrNotExist) {
			if serr := save(path, map[string]entry{}); serr != nil {
				return serr
			}
		}
		f, oerr := OpenFile(path, opts...)
		if oerr != nil {
			return oerr
		}
		created = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// Issue implements the shared method set; see Map.Issue. Two
// writers exist since #157 — the guildhall CLI and the hall's own
// redemption route — so the write takes internal/lockfile's
// exclusive lock across load, mutate, and save: concurrent mints
// serialize, and neither credential is lost.
func (s *File) Issue(ctx context.Context, member string) (string, error) {
	key, h, err := generate(member)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var mintErr error
	err = lockfile.Exclusive(s.path, func() error {
		m, lerr := load(s.path)
		if lerr != nil {
			return lerr
		}
		m[h] = entry{Member: member, Issued: issuedBy(s.now)}
		mintErr = save(s.path, m)
		return mintErr
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// Lookup implements the shared method set; see Map.Lookup. A file
// that stopped parsing authenticates nobody: fail closed, and the
// auth failures in the log are the operator's signal. The write
// lock covers the read too — every request's auth serializes
// behind this mutex plus one disk read (phase-0 scale, deliberate:
// the fresh read is what makes revocation immediate).
func (s *File) Lookup(ctx context.Context, presented string) (string, bool) {
	if presented == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := load(s.path)
	if err != nil {
		return "", false
	}
	e, ok := m[Fingerprint(presented)]
	if !ok || e.Member == "" {
		return "", false
	}
	return e.Member, true
}

// Revoke implements the shared method set; see Map.Revoke.
func (s *File) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("membertoken: revoke needs a key, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return lockfile.Exclusive(s.path, func() error {
		m, err := load(s.path)
		if err != nil {
			return err
		}
		h := Fingerprint(presented)
		if _, ok := m[h]; !ok {
			return fmt.Errorf("membertoken: no such key to revoke")
		}
		delete(m, h)
		return save(s.path, m)
	})
}

// RevokeMember implements the shared method set; see Map.RevokeMember.
func (s *File) RevokeMember(ctx context.Context, member string) (int, error) {
	if member == "" {
		return 0, fmt.Errorf(
			"membertoken: revoke needs a member, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	err := lockfile.Exclusive(s.path, func() error {
		m, err := load(s.path)
		if err != nil {
			return err
		}
		for h, e := range m {
			if e.Member == member {
				delete(m, h)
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

// Bearer extracts one presented key from the request's
// Authorization header (RFC 6750): the scheme is case-insensitive,
// anything that is not a bearer scheme is not a key. No key is not
// an error — the caller's 401 is the same for a missing, malformed,
// unknown, and revoked key (no oracle).
func Bearer(req *http.Request) (string, bool) {
	h := req.Header.Get("Authorization")
	scheme, rest, _ := strings.Cut(h, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(rest)
	if tok == "" {
		return "", false
	}
	return tok, true
}

func generate(member string) (key, hashHex string, err error) {
	if member == "" {
		return "", "", fmt.Errorf(
			"membertoken: issue needs a member, not an empty string",
		)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("membertoken: mint: %w", err)
	}
	key = Prefix + hex.EncodeToString(raw)
	return key, Fingerprint(key), nil
}

// Fingerprint is a key's storage form: SHA-256, hex — the value the
// keys file keys its entries by, and the value the ledger's
// account-accepted grant row records (#120), so the founder can
// match a ledger grant to the keys-file entry it minted. No salt —
// the keys are 256 bits of CSPRNG output, and a salt would buy
// nothing against a file leak that cannot guess them anyway.
func Fingerprint(presented string) string {
	sum := sha256.Sum256([]byte(presented))
	return hex.EncodeToString(sum[:])
}

// Option configures a store at construction. The one option today
// is the issue clock: tests inject a fixed one through the
// constructor instead of reassigning a package-level var (issue
// #433), which keeps t.Parallel honest and the store unbound from
// global state.
type Option func(*config)

// config is the resolved construction options. A nil now means the
// store falls back to time.Now at issue time.
type config struct {
	now func() time.Time
}

// WithClock sets the store's issue clock. The default is time.Now.
func WithClock(now func() time.Time) Option {
	return func(c *config) { c.now = now }
}

// applyConfig folds opts into a config.
func applyConfig(opts []Option) config {
	var c config
	for _, opt := range opts {
		opt(&c)
	}
	return c
}

// issuedBy formats an issue timestamp. A nil clock — the zero
// value's — falls back to time.Now, so a Map or File that skipped
// the constructor still issues.
func issuedBy(now func() time.Time) string {
	if now == nil {
		now = time.Now
	}
	return now().UTC().Format(time.RFC3339)
}

func load(path string) (map[string]entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("membertoken: read %s: %w", path, err)
	}
	var m map[string]entry
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf(
			"membertoken: parse %s: not a member-keys file: %w",
			path,
			err,
		)
	}
	for h, e := range m {
		if h == "" || e.Member == "" {
			return nil, fmt.Errorf("membertoken: %s: empty hash or member", path)
		}
	}
	return m, nil
}

// save writes the store atomically through internal/atomicfile
// (0600 for a fresh store; a crash mid-write leaves the old file,
// never a half-written one). An existing store keeps its mode: a
// shared-store deployment runs the stores group-accessible (the
// NixOS module's operator group, #174), and a rename that stamped
// 0600 would lock the daemon out of a file the operator just
// wrote.
func save(path string, m map[string]entry) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("membertoken: encode %s: %w", path, err)
	}
	b = append(b, '\n')
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := atomicfile.WriteMode(path, b, mode); err != nil {
		return fmt.Errorf("membertoken: write %s: %w", path, err)
	}
	return nil
}
