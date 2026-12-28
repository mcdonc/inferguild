// Package apikey is the OpenAI surface's client credential
// (issue #133): which member — and which labeled app — a Bearer
// token names — what POST /v1/chat/completions and GET /v1/models
// authenticate against. It is deliberately a third store beside
// internal/identity (the node tokens) and internal/membertoken (the
// member tokens): three credential kinds, three files, no cross-use.
// A member token never opens /v1 — the identify wiring refuses the
// mt_ prefix outright — and an API key never signs in,
// approves a link, or reads the tab.
//
// The mint discipline is membertoken's: an opaque random string
// (sk_ + 32 random bytes, hex), the file holds only the SHA-256
// hash, the plaintext prints once and lives only in the app's
// config. The label is the discipline's addition: the operator
// names the app at issue time ("laptop-openai"), and the label is
// what the metering row and the request log carry — a leak is
// attributable to the app that held it, and one revoke kills one
// app's access while the member token, the account, and every other
// token stand.
//
// Every lookup re-reads the file, the same discipline
// membertoken.File and identity.File hold: a revocation takes effect
// at the next request with no restart and no cache to go stale. A
// file that stopped parsing authenticates nobody (fail closed).
package apikey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/lockfile"
)

// Prefix begins every API key: recognizable in a config file, a log
// line pasted by mistake, or a secret-scanning pass — and useless
// without its random half. The identify wiring reads the prefix to
// route the credential: an API key (sk_) is looked up in the
// tokens store; anything else — a member token's mt_ above all —
// is refused on /v1.
const Prefix = "sk_"

// IsToken reports whether tok carries the API key prefix. The
// identify wiring routes a credential by this word: an API key is looked up
// in the tokens store, anything else is refused on /v1.
func IsToken(tok string) bool {
	return strings.HasPrefix(tok, Prefix)
}

// maxLabel bounds one token's label: it is carried verbatim in
// metering rows and log lines, and an unbounded one lets a fat
// finger bloat both forever. Generous for "laptop-openai" and its
// friends. MaxLabel is the exported word the mint route's 400-vs-500
// routing reads (#157) — the store's check stays the authority.
const (
	maxLabel = 128
	// MaxLabel is the exported alias of maxLabel.
	MaxLabel = maxLabel
)

// entry is one token's stored shape, keyed by the token's SHA-256
// hex. Label is the issue-time name of the app that holds the
// token — the leak-attribution word the metering row and the
// request log carry.
type entry struct {
	Member string `json:"member"`
	Label  string `json:"label"`
	Issued string `json:"issued,omitempty"` // RFC 3339, set at issue; audit only
}

// Store is the API-key store surface the hall drives: issue,
// lookup, revoke, sweep. The file store and the ledger-backed
// store in internal/credstore both implement it (#232).
//
// Lookup keeps a store fault apart from an unknown key (#412):
// ok is false for a token the store does not hold — unknown,
// revoked, empty — and err answers only a store that would not
// answer. An auth gate refuses both the same way (the fail-closed
// rule); an ownership check answers the unknown key its 404 and
// the fault its 500.
type Store interface {
	Issue(ctx context.Context, member, label string) (string, error)
	Lookup(
		ctx context.Context, presented string,
	) (member, label string, ok bool, err error)
	Revoke(ctx context.Context, presented string) error
	RevokeLabeled(ctx context.Context, member, label string) (int, error)
	RevokeMember(ctx context.Context, member string) (int, error)
}

// Mint mints an API key and its storage hash without touching a
// store: the ledger-backed store mints through it and inserts the
// hash itself (#232).
func Mint(member, label string) (token, hashHex string, err error) {
	return generate(member, label)
}

// Fingerprint is a key's storage form: SHA-256 hex — the value the
// api-keys file and the ledger's api_keys table key their entries
// by (#232).
func Fingerprint(presented string) string { return hash(presented) }

// Map is the in-memory store: tests and the dev loop without a
// file. NewMap copies m — the caller keeps its copy, the store its
// own. The zero value is an empty store that authenticates nobody.
type Map struct {
	mu  sync.RWMutex
	m   map[string]entry // sha256 hex → entry
	now func() time.Time // issue clock; nil means time.Now
}

// NewMap builds a Map over a hash → {member, label} map (the shape
// the file stores). A nil map authenticates nobody.
func NewMap(m map[string]entry, opts ...Option) *Map {
	out := make(map[string]entry, len(m))
	for h, e := range m {
		out[h] = e
	}
	return &Map{m: out, now: applyConfig(opts).now}
}

// Issue mints a token for member and records its hash under label.
// The plaintext is returned once — nothing in the store can
// reproduce it.
func (s *Map) Issue(
	ctx context.Context, member, label string,
) (string, error) {
	tok, h, err := generate(member, label)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]entry)
	}
	s.m[h] = entry{Member: member, Label: label, Issued: issuedBy(s.now)}
	return tok, nil
}

// Lookup resolves one presented token to its member and label. ok
// is false for an unknown, revoked, or empty token — every failure
// is the same failure, and the caller answers every one of them
// with the same 401 (no oracle). err stays nil: the map holds no
// store that can fault (#412).
func (s *Map) Lookup(
	ctx context.Context, presented string,
) (member, label string, ok bool, err error) {
	if presented == "" {
		return "", "", false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, found := s.m[hash(presented)]
	if !found || e.Member == "" {
		return "", "", false, nil
	}
	return e.Member, e.Label, true, nil
}

// ErrNoneToRevoke is Revoke's answer when the plaintext names no
// entry: the token is unknown or already revoked, not a store
// failure. Callers that answer a concurrent revoke with the same
// success distinguish it with errors.Is; a store fault keeps its
// own error. Every implementation of Store returns it — the map,
// the file, and the ledger-backed store in internal/credstore.
var ErrNoneToRevoke = errors.New(
	"apikey: no such token to revoke")

// Revoke deletes a token by its plaintext. An unknown token is
// ErrNoneToRevoke — the operator's typo should not succeed silently
// (membertoken.Store's rule, kept here). Nothing else moves: the
// member token, the account, and the member's other API keys stand.
func (s *Map) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("apikey: revoke needs a token, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := hash(presented)
	if _, ok := s.m[h]; !ok {
		return ErrNoneToRevoke
	}
	delete(s.m, h)
	return nil
}

// ErrNoneLabeled is RevokeLabeled's answer when the member and
// label name no entry: the pair is unknown, not a store failure.
// Callers that want the honest 404 distinguish it with
// errors.Is; a store fault keeps its own error.
var ErrNoneLabeled = errors.New(
	"apikey: no token of that member and label")

// RevokeLabeled deletes every token one owner and label name, and
// returns the count: the founder's path (#186). The plaintext never
// appears — the file's member and label fields name the entries,
// the hash keys delete them. Two tokens can share a label (the
// mint refuses nothing but a bad format), so one revoke kills the
// app's whole set. An unknown pair is ErrNoneLabeled: a typo'd
// name should not succeed silently (Revoke's rule, kept here).
func (s *Map) RevokeLabeled(
	ctx context.Context, member, label string,
) (int, error) {
	if member == "" || label == "" {
		return 0, fmt.Errorf("apikey: revoke needs a member and a " +
			"label, not empty strings")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for h, e := range s.m {
		if e.Member == member && e.Label == label {
			delete(s.m, h)
			n++
		}
	}
	if n == 0 {
		return 0, fmt.Errorf("%w: %q holds for %s", ErrNoneLabeled,
			label, member)
	}
	return n, nil
}

// RevokeMember deletes every token bound to member and returns the
// count. Zero is a normal answer — a member without apps — not an
// error: the disable sweep wants one honest number per store.
func (s *Map) RevokeMember(ctx context.Context, member string) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("apikey: revoke needs a member, " +
			"not an empty string")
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
// {member, label, issued}, written 0600 (the hashes are not
// secrets, the members they name are — the same discipline the
// keys file holds) and atomically, through internal/atomicfile.
//
// Every operation re-reads the file: the CLI mints and revokes
// out-of-band, and the running guildhall sees each change at the
// next request (the write lock makes the two-writer story safe —
// see File.Issue).
type File struct {
	path string
	mu   sync.Mutex
	now  func() time.Time // issue clock; nil means time.Now
}

// OpenFile opens the store at path, validating that the file exists
// and parses — a bad tokens file fails the guildhall at startup,
// not at the first request (membertoken.OpenFile's rule, kept here).
func OpenFile(path string, opts ...Option) (*File, error) {
	if _, err := load(path); err != nil {
		return nil, err
	}
	return &File{path: path, now: applyConfig(opts).now}, nil
}

// CreateFile opens the store at path, creating an empty file when
// none exists — the CLI's issue path: the first token mints the
// file. An existing file must still parse. The server never uses
// this: an authed guildhall names an existing store or fails at
// boot (a typo'd path must not boot into a guildhall that serves
// /v1 to nobody).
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

// Issue implements the shared method set; see Map.Issue. The
// cross-process lock covers the read-modify-write: the CLI and the
// mint route are two writers of one file.
func (s *File) Issue(
	ctx context.Context, member, label string,
) (string, error) {
	tok, h, err := generate(member, label)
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
		m[h] = entry{Member: member, Label: label, Issued: issuedBy(s.now)}
		mintErr = save(s.path, m)
		return mintErr
	})
	if err != nil {
		return "", err
	}
	return tok, nil
}

// Lookup implements the shared method set; see Map.Lookup. A file
// that stopped parsing answers the fault as err: an auth gate
// refuses it like an unknown (fail closed), and an ownership check
// answers the fault its 500 instead of a 404 for a key that may
// still be live (#412). The write lock covers the read too —
// every request's auth serializes behind this mutex plus one disk
// read (phase-0 scale, deliberate: the fresh read is what makes
// revocation immediate).
func (s *File) Lookup(
	ctx context.Context, presented string,
) (member, label string, ok bool, err error) {
	if presented == "" {
		return "", "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := load(s.path)
	if err != nil {
		return "", "", false, err
	}
	e, found := m[hash(presented)]
	if !found || e.Member == "" {
		return "", "", false, nil
	}
	return e.Member, e.Label, true, nil
}

// Revoke implements the shared method set; see Map.Revoke.
func (s *File) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("apikey: revoke needs a token, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return lockfile.Exclusive(s.path, func() error {
		m, err := load(s.path)
		if err != nil {
			return err
		}
		h := hash(presented)
		if _, ok := m[h]; !ok {
			return ErrNoneToRevoke
		}
		delete(m, h)
		return save(s.path, m)
	})
}

// RevokeLabeled implements the shared method set; see
// Map.RevokeLabeled.
func (s *File) RevokeLabeled(
	ctx context.Context, member, label string,
) (int, error) {
	if member == "" || label == "" {
		return 0, fmt.Errorf("apikey: revoke needs a member and a " +
			"label, not empty strings")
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
			if e.Member == member && e.Label == label {
				delete(m, h)
				n++
			}
		}
		if n == 0 {
			return fmt.Errorf("%w: %q holds for %s", ErrNoneLabeled,
				label, member)
		}
		return save(s.path, m)
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// RevokeMember implements the shared method set; see Map.RevokeMember.
func (s *File) RevokeMember(ctx context.Context, member string) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("apikey: revoke needs a member, " +
			"not an empty string")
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

func generate(member, label string) (tok, hashHex string, err error) {
	if member == "" {
		return "", "", fmt.Errorf(
			"apikey: issue needs a member, not an empty string",
		)
	}
	if err := CheckLabel(label); err != nil {
		return "", "", fmt.Errorf("apikey: issue: %w", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("apikey: mint: %w", err)
	}
	tok = Prefix + hex.EncodeToString(raw)
	return tok, hash(tok), nil
}

// CheckLabel holds the label to one plain word: non-empty, at the
// size cap, no control characters. It is the mint route's 400-vs-500
// gate too (#157) — one implementation, so the HTTP routing cannot
// drift from the store's rule. The rule is enforced at mint and
// again at load — the file is a supported hand-edit surface (the
// operator deletes an entry to revoke), so a hand-added entry with
// a giant or control-bearing label must not slip past the mint-side
// check into metering rows and log lines.
func CheckLabel(label string) error {
	if label == "" {
		return fmt.Errorf(
			"issue needs a label — the app the token names is what makes a " +
				"leak attributable",
		)
	}
	if len(label) > maxLabel {
		return fmt.Errorf(
			"label is %d bytes; %d is the cap",
			len(label), maxLabel,
		)
	}
	if strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return fmt.Errorf(
			"label carries a control character — the label lands in log lines " +
				"and ledger rows, so it must be one plain word",
		)
	}
	return nil
}

func hash(presented string) string {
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
		return nil, fmt.Errorf("apikey: read %s: %w", path, err)
	}
	var m map[string]entry
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf(
			"apikey: parse %s: not an api-keys file: %w",
			path,
			err,
		)
	}
	for h, e := range m {
		if h == "" || e.Member == "" {
			return nil, fmt.Errorf(
				"apikey: %s: empty hash or member",
				path,
			)
		}
		if err := CheckLabel(e.Label); err != nil {
			return nil, fmt.Errorf("apikey: %s: %w", path, err)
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
		return fmt.Errorf("apikey: encode %s: %w", path, err)
	}
	b = append(b, '\n')
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := atomicfile.WriteMode(path, b, mode); err != nil {
		return fmt.Errorf("apikey: write %s: %w", path, err)
	}
	return nil
}
