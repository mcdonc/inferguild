package ledger_test

// #275: the endorsement facts — the trusted tier's fuel. The vouch
// is a member_events row (kind "endorse", member the endorser,
// detail the endorsed member); the router's dispatch-time set is
// the row's projection.

import (
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestEndorsementRoundTrip pins the vouch's whole shape: the write
// is a member event, the set reads it back, and the set is the
// endorser's own — another member's vouches stay out.
func TestEndorsementRoundTrip(t *testing.T) {
	s := openStore(t)
	for _, name := range []string{"ada", "bob", "cy"} {
		if err := s.EnsureMember(name); err != nil {
			t.Fatalf("EnsureMember(%s): %v", name, err)
		}
	}
	if err := s.RecordEndorsement("ada", "bob"); err != nil {
		t.Fatalf("RecordEndorsement: %v", err)
	}
	if err := s.RecordEndorsement("ada", "cy"); err != nil {
		t.Fatalf("RecordEndorsement: %v", err)
	}
	if err := s.RecordEndorsement("bob", "ada"); err != nil {
		t.Fatalf("RecordEndorsement: %v", err)
	}

	set, err := s.EndorsedMembers("ada")
	if err != nil {
		t.Fatalf("EndorsedMembers: %v", err)
	}
	if !set["bob"] || !set["cy"] || len(set) != 2 {
		t.Fatalf("ada's set = %v, want {bob, cy}", set)
	}
	// bob's vouch is his own row, not ada's.
	bobSet, err := s.EndorsedMembers("bob")
	if err != nil {
		t.Fatalf("EndorsedMembers(bob): %v", err)
	}
	if !bobSet["ada"] || len(bobSet) != 1 {
		t.Fatalf("bob's set = %v, want {ada}", bobSet)
	}

	// The row is a visible member event, the tab's shape.
	events, err := s.Events("ada")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	found := 0
	for _, e := range events {
		if e.Kind == ledger.EventEndorsed {
			found++
			if e.Member != "ada" || (e.Detail != "bob" && e.Detail != "cy") {
				t.Fatalf("endorsement row = %+v, want ada → bob/cy", e)
			}
		}
	}
	if found != 2 {
		t.Fatalf("ada carries %d endorsement rows, want 2: %+v", found, events)
	}
}

// TestEndorsedMembersEmpty pins the quiet shapes: an endorser with
// no vouches gets an empty set, not an error — their trusted-tier
// requests simply find no endorsed nodes.
func TestEndorsedMembersEmpty(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	set, err := s.EndorsedMembers("ada")
	if err != nil {
		t.Fatalf("EndorsedMembers: %v", err)
	}
	if len(set) != 0 {
		t.Fatalf("set = %v, want empty", set)
	}
	// An address event is not a vouch: the walk keeps only the
	// endorse kind.
	if err := s.RecordAddress("ada", "ada@example.com"); err != nil {
		t.Fatalf("RecordAddress: %v", err)
	}
	set, err = s.EndorsedMembers("ada")
	if err != nil {
		t.Fatalf("EndorsedMembers: %v", err)
	}
	if len(set) != 0 {
		t.Fatalf("set = %v, want empty — an address is not a vouch", set)
	}
}

// TestEndorsementDuplicatesAreTheSet pins the set's absorbency: the
// same vouch twice lands in the set once (the ledger keeps both
// rows — history — and the projection is a set).
func TestEndorsementDuplicatesAreTheSet(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.EnsureMember("bob"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.RecordEndorsement("ada", "bob"); err != nil {
		t.Fatalf("RecordEndorsement: %v", err)
	}
	if err := s.RecordEndorsement("ada", "bob"); err != nil {
		t.Fatalf("RecordEndorsement (second): %v", err)
	}
	set, err := s.EndorsedMembers("ada")
	if err != nil {
		t.Fatalf("EndorsedMembers: %v", err)
	}
	if len(set) != 1 || !set["bob"] {
		t.Fatalf("set = %v, want {bob} once", set)
	}
}

// TestEndorsementRefusals pins the write's honest refusals: no
// endorser, no target, and a target that is not a member — a vouch
// names somebody.
func TestEndorsementRefusals(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.RecordEndorsement("", "bob"); err == nil {
		t.Fatal("an endorsement without an endorser was recorded")
	}
	if err := s.RecordEndorsement("ada", ""); err == nil {
		t.Fatal("an endorsement without a target was recorded")
	}
	if err := s.RecordEndorsement("ada", "nobody"); err == nil {
		t.Fatal("a vouch for a non-member was recorded")
	}
	if err := s.RecordEndorsement("ghost", "ada"); err == nil {
		t.Fatal("an endorsement from a non-member was recorded")
	}
	set, err := s.EndorsedMembers("ada")
	if err != nil {
		t.Fatalf("EndorsedMembers: %v", err)
	}
	if len(set) != 0 {
		t.Fatalf("set = %v, want empty after the refusals", set)
	}
	if _, err := s.EndorsedMembers(""); err == nil {
		t.Fatal("the empty member's set was answered without error")
	}
}

// TestSelfEndorsement pins the member's own vouch: a member may
// endorse themselves, and their own nodes then take their
// trusted-tier requests — the vouch is theirs to give.
func TestSelfEndorsement(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.RecordEndorsement("ada", "ada"); err != nil {
		t.Fatalf("RecordEndorsement (self): %v", err)
	}
	set, err := s.EndorsedMembers("ada")
	if err != nil {
		t.Fatalf("EndorsedMembers: %v", err)
	}
	if !set["ada"] || len(set) != 1 {
		t.Fatalf("set = %v, want {ada}", set)
	}
}
