package session

import (
	"context"
	"strings"
	"testing"
	"time"
)

// fakeClock drives the Map's window: mint at the base time, then
// walk the clock forward to age the session without sleeping.
func fakeClock(at *time.Time) func() time.Time {
	return func() time.Time { return *at }
}

func TestMintShape(t *testing.T) {
	id, h, err := Mint("alice")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !strings.HasPrefix(id, Prefix) {
		t.Errorf("id %q lacks the %s prefix", id, Prefix)
	}
	if len(id) != len(Prefix)+64 {
		t.Errorf("id %q is %d bytes, want %s + 64 hex", id, len(id), Prefix)
	}
	if got := Fingerprint(id); got != h {
		t.Errorf("Mint's hash %q != Fingerprint(id) %q", h, got)
	}
	if _, _, err := Mint(""); err == nil {
		t.Error("Mint(\"\") succeeded, want an error")
	}
}

func TestMapMintLookupRevoke(t *testing.T) {
	ctx := context.Background()
	s := NewMap()
	id, err := s.Mint(ctx, "alice")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if member, ok := s.Lookup(ctx, id); !ok || member != "alice" {
		t.Fatalf("Lookup = (%q, %v), want (alice, true)", member, ok)
	}
	if _, ok := s.Lookup(ctx, ""); ok {
		t.Error("Lookup(\"\") = true, want false")
	}
	if _, ok := s.Lookup(ctx, "gs_someoneelses"); ok {
		t.Error("Lookup(unknown) = true, want false")
	}
	if err := s.Revoke(ctx, id); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok := s.Lookup(ctx, id); ok {
		t.Error("a revoked session still looks up")
	}
	if err := s.Revoke(ctx, id); !strings.Contains(err.Error(),
		"no such session") {
		t.Errorf("second Revoke = %v, want the no-such-session error", err)
	}
}

func TestMapRollingExpiry(t *testing.T) {
	ctx := context.Background()
	base := time.Now().UTC()
	at := base
	s := &Map{m: make(map[string]entry), now: fakeClock(&at)}
	id, err := s.Mint(ctx, "alice")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	// Aged to the window's edge: still alive, and the lookup
	// slides the expiry a full window forward.
	at = base.Add(TTL - time.Second)
	if _, ok := s.Lookup(ctx, id); !ok {
		t.Fatal("the session expired before its window did")
	}
	at = base.Add(TTL - time.Second).Add(TTL / 2)
	if _, ok := s.Lookup(ctx, id); !ok {
		t.Fatal("the rolling window did not carry the session")
	}
	// Past the slid expiry: dead, and the row is gone.
	at = at.Add(TTL)
	if _, ok := s.Lookup(ctx, id); ok {
		t.Error("the session outlived its slid window")
	}
	if len(s.m) != 0 {
		t.Errorf("the expired entry lingers: %d rows", len(s.m))
	}
}

func TestMapRevokeMember(t *testing.T) {
	ctx := context.Background()
	s := NewMap()
	a1, _ := s.Mint(ctx, "alice")
	a2, _ := s.Mint(ctx, "alice")
	b1, _ := s.Mint(ctx, "bob")
	n, err := s.RevokeMember(ctx, "alice")
	if err != nil || n != 2 {
		t.Fatalf("RevokeMember(alice) = (%d, %v), want (2, nil)", n, err)
	}
	if _, ok := s.Lookup(ctx, a1); ok {
		t.Error("alice's first session survived the sweep")
	}
	if _, ok := s.Lookup(ctx, a2); ok {
		t.Error("alice's second session survived the sweep")
	}
	if _, ok := s.Lookup(ctx, b1); !ok {
		t.Error("the sweep took bob's session too")
	}
	if n, err := s.RevokeMember(ctx, "alice"); err != nil || n != 0 {
		t.Errorf("empty RevokeMember = (%d, %v), want (0, nil)", n, err)
	}
}

// TestMapZeroValue: the zero Map mints and looks up — the nil map
// and the nil clock are filled on first use, the zero value's
// promise.
func TestMapZeroValue(t *testing.T) {
	ctx := context.Background()
	var s Map
	id, err := s.Mint(ctx, "alice")
	if err != nil {
		t.Fatalf("zero-value Mint: %v", err)
	}
	if member, ok := s.Lookup(ctx, id); !ok || member != "alice" {
		t.Errorf("zero-value Lookup = (%q, %v), want (alice, true)",
			member, ok)
	}
	// A second zero value: the mint above set the first clock, so
	// the lookup's own nil-clock fill needs its own zero value.
	var s2 Map
	if _, ok := s2.Lookup(ctx, "gs_nobody"); ok {
		t.Error("the zero Map looked up a session")
	}
}

// TestMapArgumentRefusals: the empty arguments the store refuses
// before touching storage.
func TestMapArgumentRefusals(t *testing.T) {
	ctx := context.Background()
	s := NewMap()
	if _, err := s.Mint(ctx, ""); err == nil {
		t.Error("Mint(\"\") succeeded, want an error")
	}
	if err := s.Revoke(ctx, ""); err == nil {
		t.Error("Revoke(\"\") succeeded, want an error")
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Error("RevokeMember(\"\") succeeded, want an error")
	}
}
