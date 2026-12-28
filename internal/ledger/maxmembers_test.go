package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestMemberCountPinsTheCount(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)

	if n, err := s.MemberCount(ctx); err != nil || n != 0 {
		t.Fatalf("MemberCount on a fresh store = %d, %v; want 0", n, err)
	}
	seedMembers(t, s, "ada", "brin", "cy")
	if n, err := s.MemberCount(ctx); err != nil || n != 3 {
		t.Fatalf("MemberCount = %d, %v; want 3", n, err)
	}

	seedMembers(t, s, "dev")
	if n, err := s.MemberCount(ctx); err != nil || n != 3 {
		t.Fatalf("MemberCount with dev seeded = %d, %v; want 3",
			n, err)
	}
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'cy', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.DisableMember(ctx, "cy"); err != nil {
		t.Fatalf("DisableMember(cy): %v", err)
	}
	if n, err := s.MemberCount(ctx); err != nil || n != 2 {
		t.Fatalf("MemberCount after the disable = %d, %v; want 2", n, err)
	}

	if _, _, _, _, err := s.DisableMember(ctx, "ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	if n, err := s.MemberCount(ctx); err != nil || n != 2 {
		t.Fatalf("MemberCount after the empty disable = %d, %v; want 2",
			n, err)
	}
}

func TestAdmitGrowthPinsTheGrowthQuestion(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'ada', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.DisableMember(ctx, "ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	for name, want := range map[string]bool{
		"ada":            true,
		"ghost":          true,
		"brin":           false,
		ledger.BoxMember: false,
	} {
		grows, err := s.AdmitGrowth(ctx, name)
		if err != nil || grows != want {
			t.Errorf("AdmitGrowth(%s) = %t, %v; want %t",
				name, grows, err, want)
		}
	}
	if _, err := s.AdmitGrowth(ctx, ""); err == nil {
		t.Error("the empty name was accepted")
	}
}

func TestGrantRedeemedClearsTheMark(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada", "brin", "cy")
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'cy', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.DisableMember(ctx, "cy"); err != nil {
		t.Fatalf("DisableMember(cy): %v", err)
	}
	if grows, err := s.AdmitGrowth(ctx, "cy"); err != nil || !grows {
		t.Fatalf("AdmitGrowth(disabled cy) = %t, %v; want true", grows, err)
	}
	id := mintCode(t, s)
	if err := s.GrantRedeemed(ctx, id, "cy", "hash_one", 0); err != nil {
		t.Fatalf("GrantRedeemed: %v", err)
	}
	if grows, err := s.AdmitGrowth(ctx, "cy"); err != nil || grows {
		t.Fatalf("AdmitGrowth(re-admitted cy) = %t, %v; want false",
			grows, err)
	}
	if n, err := s.MemberCount(ctx); err != nil || n != 3 {
		t.Fatalf("MemberCount after the re-admission = %d, %v; want 3",
			n, err)
	}

	if _, _, _, _, err := s.DisableMember(ctx, "cy"); err != nil {
		t.Fatalf("second DisableMember(cy): %v", err)
	}
	err := s.GrantRedeemed(ctx, id, "cy", "hash_two", 0)
	if !errors.Is(err, ledger.ErrInvitationSpent) {
		t.Fatalf("spent GrantRedeemed = %v; want ErrInvitationSpent", err)
	}
	if grows, err := s.AdmitGrowth(ctx, "cy"); err != nil || !grows {
		t.Fatalf("AdmitGrowth after the rollback = %t, %v; want true",
			grows, err)
	}
	if n, err := s.MemberCount(ctx); err != nil || n != 2 {
		t.Fatalf("MemberCount after the rollback = %d, %v; want 2", n, err)
	}
}

func TestMigrationV18Composes(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada")
	if got := countRows(t, s,
		`SELECT count(*) FROM members WHERE disabled = ''`); got != 2 {
		t.Fatalf("enabled member rows = %d; want 2 (ada and the box)",
			got)
	}

	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'ada', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.DisableMember(ctx, "ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	var marked string
	if err := s.DB().QueryRow(
		`SELECT disabled FROM members WHERE name = 'ada'`,
	).Scan(&marked); err != nil {
		t.Fatalf("read the mark: %v", err)
	}
	if _, err := time.Parse(time.RFC3339Nano, marked); err != nil {
		t.Errorf("the mark %q is not a timestamp: %v", marked, err)
	}
}

// mintCodeFor mints a live invitation for one invitee, so a run can
// hold several codes in several hands at once.
func mintCodeFor(
	t *testing.T, s *ledger.Store, invitee string, nth int,
) int64 {
	ctx := context.Background()
	t.Helper()
	inv, err := s.DraftInvitation(ctx,
		invitee, invitee+"@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation(%s): %v", invitee, err)
	}
	if _, err := s.CosignInvitation(ctx, inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation(%d): %v", inv.ID, err)
	}
	code := fmt.Sprintf("inv_CODE%d", nth)
	minted, err := s.MintInvitation(ctx,
		inv.ID, code, time.Now().Add(time.Hour),
	)
	if err != nil {
		t.Fatalf("MintInvitation(%s): %v", invitee, err)
	}
	return minted.ID
}

// TestGrantRedeemedRefusesAtTheCap: the backstop inside the grant's
// transaction. Two members enabled, a cap of three: the third mint
// lands, the fourth is refused with ErrGuildFull and rolls back
// whole — no member row, no token, the code stays live.
func TestGrantRedeemedRefusesAtTheCap(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")
	id := mintCodeFor(t, s, "cy", 1)

	if err := s.GrantRedeemed(ctx, id, "cy", "hash_cy", 3); err != nil {
		t.Fatalf("GrantRedeemed at count 2 of a cap of 3: %v", err)
	}
	if n, err := s.MemberCount(ctx); err != nil || n != 3 {
		t.Fatalf("MemberCount = %d, %v; want 3", n, err)
	}

	id2 := mintCodeFor(t, s, "dee", 2)
	err := s.GrantRedeemed(ctx, id2, "dee", "hash_dee", 3)
	if !errors.Is(err, ledger.ErrGuildFull) {
		t.Fatalf("GrantRedeemed at the cap = %v, want ErrGuildFull", err)
	}
	if got := countRows(t, s,
		`SELECT count(*) FROM members WHERE name = 'dee'`); got != 0 {
		t.Fatalf("the refused mint left a member row: %d", got)
	}
	if got := countRows(t, s,
		`SELECT count(*) FROM member_tokens`+
			` WHERE token_hash = 'hash_dee'`); got != 0 {
		t.Fatalf("the refused mint left a token row: %d", got)
	}
	// The refused code stays live: a slot opens and the same mint
	// lands through it.
	if _, _, _, _, err := s.DisableMember(ctx, "cy"); err != nil {
		t.Fatalf("DisableMember(cy): %v", err)
	}
	if err := s.GrantRedeemed(ctx, id2, "dee", "hash_dee", 3); err != nil {
		t.Fatalf("GrantRedeemed after a slot opened: %v", err)
	}
	if n, err := s.MemberCount(ctx); err != nil || n != 3 {
		t.Fatalf("MemberCount after the re-admission = %d, %v; want 3",
			n, err)
	}
}

// TestGrantRedeemedCapHoldsUnderConcurrency: the race the backstop
// exists for. Six minted codes, six goroutines, one slot: exactly
// one grant lands and the other five are refused with ErrGuildFull.
// Before the backstop, the cap check lived outside the grant's
// transaction, and every goroutine that read the count before any
// mint committed would have minted — the guild would hold eight
// members of a cap of three.
func TestGrantRedeemedCapHoldsUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")
	names := []string{"cy", "dee", "eve", "fay", "gia", "hil"}
	ids := make([]int64, len(names))
	for i, n := range names {
		ids[i] = mintCodeFor(t, s, n, i+1)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var ok, full int
	for i, n := range names {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			err := s.GrantRedeemed(ctx, ids[idx], name,
				fmt.Sprintf("hash_%s", name), 3)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ledger.ErrGuildFull):
				full++
			default:
				t.Errorf("grant for %s: %v", name, err)
			}
		}(i, n)
	}
	wg.Wait()

	if ok != 1 || full != len(names)-1 {
		t.Errorf("grants: %d landed, %d refused full; want 1 and %d — "+
			"two members already stood of a cap of three",
			ok, full, len(names)-1)
	}
	if n, err := s.MemberCount(ctx); err != nil || n != 3 {
		t.Fatalf("MemberCount = %d, %v; want 3 — the cap held under "+
			"the race", n, err)
	}
}
