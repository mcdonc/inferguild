// Package session is the board's browser login (issue #437): a
// member pastes the member token once, the hall mints a session,
// and the browser carries the session's ID in a cookie — the
// member token itself never reaches the browser beyond the one
// login POST.
//
// A session ID is an opaque random string (gs_ + 32 random bytes,
// hex), the member token's own shape. The store holds only the
// ID's SHA-256 hash — never the ID itself — so a read of the
// storage yields no usable credential, exactly the member-token
// store's story. The ID is sent once, in the Set-Cookie reply,
// and lives only in the browser.
//
// The session's scope is reads alone: the board page. It is the
// tier's fifth credential (#437's charter amendment), and the
// scope table in DESIGN.md names it. No member act answers it;
// the member token stays the only key to those.
//
// Expiry is rolling, thirty days: every lookup slides the window
// forward, and the hall re-sets the cookie with it — an expired
// session is the same failure as an unknown one, the login page
// again, no oracle. Revoke takes one session (logout) or every
// session a member holds (the interface the disable sweep's
// store-side shape answers; the hall's own sweep runs the
// ledger's DeleteSessionsByMember in the disable's transaction).
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Prefix begins every session ID: recognizable in a log line
// pasted by mistake, and useless without its random half.
const Prefix = "gs_"

// TTL is the session's rolling expiry window (#437): thirty days,
// the ledger's own window size. Each lookup slides it forward.
const TTL = 30 * 24 * time.Hour

// ErrUnknown is Revoke's answer for an ID the store never held or
// already dropped: a revoke that names nothing is an error, not a
// silent success. Both stores return it (the ledger-backed one
// wrapped), so a logout can tell "already gone" from a broken
// store.
var ErrUnknown = errors.New("session: no such session to revoke")

// Store is the session store surface the hall drives: mint,
// lookup, revoke, revoke-member. The in-memory store here and the
// ledger-backed store in internal/credstore both implement it.
type Store interface {
	Mint(ctx context.Context, member string) (string, error)
	Lookup(ctx context.Context, presented string) (string, bool)
	Revoke(ctx context.Context, presented string) error
	RevokeMember(ctx context.Context, member string) (int, error)
}

// Mint mints a session ID and its storage hash without touching a
// store: the ledger-backed store mints through it and inserts the
// hash in the same transaction as the mint's member-event row.
func Mint(member string) (id, hashHex string, err error) {
	return generate(member)
}

// Fingerprint is a session ID's storage form: SHA-256, hex — the
// value the sessions table keys its rows by, and the value the
// mint and revoke events record as their detail, so an operator
// can match an event to the row it speaks of. No salt, the member
// token's own rule: the IDs are 256 bits of CSPRNG output.
func Fingerprint(presented string) string {
	sum := sha256.Sum256([]byte(presented))
	return hex.EncodeToString(sum[:])
}

// Map is the in-memory store: tests and any surface that holds no
// ledger. The zero value is an empty store that authenticates
// nobody and mints on the wall clock.
type Map struct {
	mu  sync.RWMutex
	m   map[string]entry // sha256 hex → entry
	now func() time.Time
}

// entry is one session's stored shape, keyed by the ID's SHA-256
// hex.
type entry struct {
	Member  string
	Expires time.Time
}

// NewMap builds an empty Map.
func NewMap() *Map {
	return &Map{m: make(map[string]entry), now: time.Now}
}

// Mint mints a session for member and records its hash. The ID is
// returned once — nothing in the store can reproduce it.
func (s *Map) Mint(ctx context.Context, member string) (string, error) {
	id, h, err := generate(member)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]entry)
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.m[h] = entry{Member: member, Expires: s.now().Add(TTL)}
	return id, nil
}

// Lookup resolves one presented ID to its member. ok is false for
// an unknown, revoked, or expired ID — every failure is the same
// failure, and the caller answers every one of them the same way
// (no oracle). A hit slides the expiry forward: the window rolls
// on use. An expired entry is deleted here, the lazy sweep.
func (s *Map) Lookup(ctx context.Context, presented string) (string, bool) {
	if presented == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.now == nil {
		s.now = time.Now
	}
	e, ok := s.m[Fingerprint(presented)]
	if !ok {
		return "", false
	}
	if e.Member == "" || !e.Expires.After(s.now()) {
		delete(s.m, Fingerprint(presented))
		return "", false
	}
	e.Expires = s.now().Add(TTL)
	s.m[Fingerprint(presented)] = e
	return e.Member, true
}

// Revoke deletes a session by its ID. An unknown ID is an error —
// a logout for a session that is already gone should not succeed
// silently (the member-token store's own rule).
func (s *Map) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("session: revoke needs an ID, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := Fingerprint(presented)
	if _, ok := s.m[h]; !ok {
		return ErrUnknown
	}
	delete(s.m, h)
	return nil
}

// RevokeMember deletes every session bound to member and returns
// the count. Zero is a normal answer — the disable sweep wants one
// honest number per store.
func (s *Map) RevokeMember(ctx context.Context, member string) (int, error) {
	if member == "" {
		return 0, fmt.Errorf(
			"session: revoke needs a member, not an empty string")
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

func generate(member string) (id, hashHex string, err error) {
	if member == "" {
		return "", "", fmt.Errorf(
			"session: mint needs a member, not an empty string",
		)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("session: mint: %w", err)
	}
	id = Prefix + hex.EncodeToString(raw)
	return id, Fingerprint(id), nil
}
