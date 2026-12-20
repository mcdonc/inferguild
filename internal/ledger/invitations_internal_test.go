package ledger

import (
	"path/filepath"
	"testing"
)

// TestAttestationImmutable pins the trigger (#117): once the draft
// lands, nothing rewrites who vouched for whom, for whom, or why —
// an UPDATE may move only the lifecycle (cosigner, status, the
// timestamps, the code). Raw SQL, because the store's own methods
// never touch the attested fields: this proves the database holds
// the line even when a future writer forgets.
func TestAttestationImmutable(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, n := range []string{"ada", "brin"} {
		if err := s.EnsureMember(n); err != nil {
			t.Fatalf("EnsureMember(%s): %v", n, err)
		}
	}
	inv, err := s.DraftInvitation(
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	for name, stmt := range map[string]string{
		"reason":  "UPDATE invitations SET reason = 'different'",
		"email":   "UPDATE invitations SET email = 'other@example.com'",
		"invitee": "UPDATE invitations SET invitee = 'someone else'",
		"sponsor": "UPDATE invitations SET sponsor = 'brin'",
	} {
		if _, err := s.db.Exec(
			stmt+" WHERE id = ?",
			inv.ID,
		); err == nil {
			t.Errorf("%s rewrite was accepted", name)
		}
	}
	// The lifecycle fields still move.
	if _, err := s.CosignInvitation(inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation after the probes: %v", err)
	}
}
