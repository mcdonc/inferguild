package ledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
	"github.com/mcdonc/inferguild/internal/reliability"
	"github.com/mcdonc/inferguild/protocol"
)

// The store's fault paths (issue #438): every refusal arm driven
// once, three ways. A canceled context fails each query before it
// runs, which is how the hall sees a shutdown mid-act. Broken
// arguments (empty names, negative amounts) fail the validations
// before any query runs. Corrupt rows — SQLite keeps any type in
// any column — fail the reads' scans and timestamp parses. The
// backup arms run against a scratch tree.

// deadCtx is a context already canceled: the queries below fail
// before the driver runs them.
func deadCtx() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx, cancel
}

func seededStore(t *testing.T) *Store {
	t.Helper()
	return seedWide(t)
}

// TestStoreRefusesADeadContext drives every Store method with a
// context that is already canceled. Each must answer an error, not
// a half-written store.
func TestStoreRefusesADeadContext(t *testing.T) {
	s := seededStore(t)
	dead, cancel := deadCtx()
	defer cancel()

	calls := []struct {
		name string
		run  func() error
	}{
		{"absence seen set", func() error {
			return s.SetAbsenceSeen(dead, "n_1", "m_1", wideNow)
		}},
		{"absence seen list", func() error {
			_, err := s.AbsenceSeen(dead)
			return err
		}},
		{"absence drop node", func() error {
			return s.DropAbsenceNode(dead, "n_1")
		}},
		{"absence drop seen", func() error {
			return s.DropAbsenceSeen(dead, "n_1", "m_1")
		}},
		{"absence episode set", func() error {
			return s.SetAbsenceEpisode(dead, AbsenceEpisode{
				Subject: "n_1", Kind: AbsenceNode, OpenedAt: wideNow,
			})
		}},
		{"absence episode get", func() error {
			_, _, err := s.AbsenceEpisode(dead, "n_1", AbsenceNode)
			return err
		}},
		{"absence episodes list", func() error {
			_, err := s.AbsenceEpisodes(dead)
			return err
		}},
		{"absence drop episode", func() error {
			return s.DropAbsenceEpisode(dead, "n_1", AbsenceNode)
		}},
		{"absence owner day", func() error {
			_, _, err := s.AbsenceOwnerMailDay(dead, "brin")
			return err
		}},
		{"absence owner day set", func() error {
			return s.SetAbsenceOwnerMailDay(dead, "brin", "2026-06-07")
		}},
		{"member event", func() error {
			return s.AddMemberEvent(dead, "brin", "kind", "detail")
		}},
		{"balance", func() error {
			_, err := s.Balance(dead, "brin")
			return err
		}},
		{"sweep opt-out clear", func() error {
			return s.ClearSweepOptOut(dead, "cy", "back")
		}},
		{"cosign invitation", func() error {
			_, err := s.CosignInvitation(dead, 1, "brin")
			return err
		}},
		{"decide proposal", func() error {
			_, err := s.DecideProposal(
				dead, "brin", "wide-8b-q4", ProposalApproved, "ok", "", wideNow,
			)
			return err
		}},
		{"disable member", func() error {
			_, _, _, _, err := s.DisableMember(dead, "cy")
			return err
		}},
		{"draft invitation", func() error {
			_, err := s.DraftInvitation(
				dead, "cy", "cy@example.com", "why", "ada",
			)
			return err
		}},
		{"draw", func() error {
			_, err := s.Draw(dead, "brin", 10, 24*time.Hour, wideNow, 500)
			return err
		}},
		{"draw caps", func() error {
			_, err := s.DrawCaps(dead)
			return err
		}},
		{"elevate", func() error { return s.Elevate(dead, "brin", "why") }},
		{"ensure member", func() error {
			return s.EnsureMember(dead, "zed")
		}},
		{"entries", func() error {
			_, err := s.Entries(dead)
			return err
		}},
		{"members", func() error {
			_, err := s.Members(dead)
			return err
		}},
		{"guild members", func() error {
			_, err := s.GuildMembers(dead)
			return err
		}},
		{"earnings", func() error {
			_, err := s.Earnings(dead, "brin")
			return err
		}},
		{"grants", func() error {
			_, err := s.Grants(dead)
			return err
		}},
		{"entries for", func() error {
			_, err := s.EntriesFor(dead, "brin", 10)
			return err
		}},
		{"events", func() error {
			_, err := s.Events(dead, "brin")
			return err
		}},
		{"flagged jobs", func() error {
			_, err := s.FlaggedJobs(dead)
			return err
		}},
		{"floor", func() error {
			_, _, err := s.Floor(dead, "brin")
			return err
		}},
		{"set floor", func() error {
			return s.SetFloor(dead, "brin", 10)
		}},
		{"genesis", func() error {
			_, err := s.Genesis(dead)
			return err
		}},
		{"gift", func() error {
			_, err := s.Gift(dead, "brin", "cy", 5, "hi", 0)
			return err
		}},
		{"grant invitation", func() error {
			return s.GrantInvitation(dead, 1, "hash")
		}},
		{"member facts", func() error {
			_, _, _, err := s.MemberFacts(dead, "brin")
			return err
		}},
		{"insert metered", func() error {
			return s.InsertMetered(dead, Metered{
				Job: "j_d", Member: "brin", Node: "n_1", Model: "m_1",
			})
		}},
		{"invitation", func() error {
			_, err := s.Invitation(dead, 1)
			return err
		}},
		{"invitation by code", func() error {
			_, err := s.InvitationByCode(dead, "inv_WIDE")
			return err
		}},
		{"invitations", func() error {
			_, err := s.Invitations(dead)
			return err
		}},
		{"invitations for", func() error {
			_, err := s.InvitationsFor(dead, "ada")
			return err
		}},
		{"is system", func() error {
			_, err := s.IsSystem(dead, "brin")
			return err
		}},
		{"leaderboard", func() error {
			_, err := s.Leaderboard(dead, 24*time.Hour, wideNow)
			return err
		}},
		{"max job num", func() error {
			_, err := s.MaxJobNum(dead)
			return err
		}},
		{"member count", func() error {
			_, err := s.MemberCount(dead)
			return err
		}},
		{"metered", func() error {
			_, err := s.Metered(dead, "j_1")
			return err
		}},
		{"mint invitation", func() error {
			_, err := s.MintInvitation(
				dead, 1, "inv_X", wideNow.Add(time.Hour),
			)
			return err
		}},
		{"pending invitations", func() error {
			_, err := s.PendingInvitations(dead)
			return err
		}},
		{"pending proposal", func() error {
			_, err := s.PendingProposal(dead, "brin", "wide-8b-q4")
			return err
		}},
		{"pending proposals", func() error {
			_, err := s.PendingProposals(dead)
			return err
		}},
		{"pending proposals for model", func() error {
			_, err := s.PendingProposalsForModel(dead, "wide-8b-q4")
			return err
		}},
		{"propose model", func() error {
			_, _, err := s.ProposeModel(dead, "brin", "n_1", validWidePropose(),
				0, 0, wideNow)
			return err
		}},
		{"proposals for", func() error {
			_, err := s.ProposalsFor(dead, "brin")
			return err
		}},
		{"record address", func() error {
			return s.RecordAddress(dead, "brin", "b@example.com")
		}},
		{"reliability load", func() error {
			_, err := s.ReliabilityLoad(dead, wideNow)
			return err
		}},
		{"reliability prune", func() error {
			_, err := s.ReliabilityPruneBefore(dead, wideNow)
			return err
		}},
		{"reliability save", func() error {
			return s.ReliabilitySave(dead, reliabilityBucket())
		}},
		{"reverse", func() error {
			_, err := s.Reverse(dead, "j_1")
			return err
		}},
		{"replay balances", func() error {
			_, err := s.ReplayBalances(dead)
			return err
		}},
		{"self-execute invitation", func() error {
			_, err := s.SelfExecuteInvitation(
				dead, "cy", "cy@example.com", "why", "ada", "inv_X",
				wideNow.Add(time.Hour),
			)
			return err
		}},
		{"set draw cap", func() error {
			return s.SetDrawCap(dead, "brin", 500, "why")
		}},
		{"snapshot", func() error {
			_, err := s.Snapshot(dead, t.TempDir())
			return err
		}},
		{"sweep", func() error {
			_, err := s.Sweep(dead, SweepOpts{
				Day: SweepDay(wideNow, 24*time.Hour), Interval: "24h0m0s",
				Now: wideNow,
			})
			return err
		}},
		{"sweep logs", func() error {
			_, err := s.SweepLogs(dead)
			return err
		}},
		{"sweep opt-outs", func() error {
			_, err := s.SweepOptOuts(dead)
			return err
		}},
		{"address of", func() error {
			_, _, err := s.AddressOf(dead, "brin")
			return err
		}},
		{"admit growth", func() error {
			_, err := s.AdmitGrowth(dead, "brin")
			return err
		}},
	}
	for _, c := range calls {
		if err := c.run(); err == nil {
			t.Errorf("%s: the dead context reached no query", c.name)
		}
	}
	if _, err := s.Balance(context.Background(), "brin"); err != nil {
		t.Errorf("balance after the dead sweep: %v", err)
	}
}

// TestStoreRefusesBrokenArguments drives the validations: empty
// names, unknown members, out-of-range amounts. Each refusal is a
// distinct sentence the callers pin.
func TestStoreRefusesBrokenArguments(t *testing.T) {
	s := seededStore(t)
	ctx := context.Background()

	notes := []struct {
		name string
		run  func() error
		want string
	}{
		{"open empty", func() error {
			_, err := Open(ctx, "")
			return err
		}, "open needs a path"},
		{"is system empty", func() error {
			_, err := s.IsSystem(ctx, "")
			return err
		}, "system check"},
		{"balance empty", func() error {
			_, err := s.Balance(ctx, "")
			return err
		}, "balance needs a member"},
		{"entries for empty", func() error {
			_, err := s.EntriesFor(ctx, "", 10)
			return err
		}, "entries for"},
		{"events empty", func() error {
			_, err := s.Events(ctx, "")
			return err
		}, "events needs a member"},
		{"earnings empty", func() error {
			_, err := s.Earnings(ctx, "")
			return err
		}, "earnings needs a member"},
		{"floor empty", func() error {
			_, _, err := s.Floor(ctx, "")
			return err
		}, "floor needs a member"},
		{"set floor empty", func() error {
			return s.SetFloor(ctx, "", 10)
		}, "floor needs a member"},
		{"set floor positive", func() error {
			return s.SetFloor(ctx, "brin", 10)
		}, "a floor is negative or zero"},
		{"member event empty", func() error {
			return s.AddMemberEvent(ctx, "", "kind", "detail")
		}, "needs a member and a kind"},
		{"metered empty job", func() error {
			_, err := s.Metered(ctx, "")
			return err
		}, "metered needs a job"},
		{"draw empty member", func() error {
			_, err := s.Draw(ctx, "", 10, 24*time.Hour, wideNow, 500)
			return err
		}, "draw needs a member"},
		{"draw negative", func() error {
			_, err := s.Draw(ctx, "brin", -1, 24*time.Hour, wideNow, 500)
			return err
		}, "groats are positive, not -1"},
		{"draw zero", func() error {
			_, err := s.Draw(ctx, "brin", 0, 24*time.Hour, wideNow, 500)
			return err
		}, "groats are positive, not 0"},
		{"draw negative default", func() error {
			_, err := s.Draw(ctx, "brin", 10, 24*time.Hour, wideNow, -1)
			return err
		}, "draw cap default"},
		{"draw ghost", func() error {
			_, err := s.Draw(ctx, "ghost", 10, 24*time.Hour, wideNow, 500)
			return err
		}, "no such member ghost"},
		{"draw cap ghost", func() error {
			return s.SetDrawCap(ctx, "ghost", 500, "why")
		}, "draw cap: no such member"},
		{"gift empty", func() error {
			_, err := s.Gift(ctx, "", "cy", 5, "hi", 0)
			return err
		}, "gift needs a giver and a receiver"},
		{"gift negative", func() error {
			_, err := s.Gift(ctx, "brin", "cy", -5, "hi", 0)
			return err
		}, "groats are positive, not -5"},
		{"gift ghost", func() error {
			_, err := s.Gift(ctx, "ghost", "cy", 5, "hi", 0)
			return err
		}, "member ghost is unknown"},
		{"reverse empty", func() error {
			_, err := s.Reverse(ctx, "")
			return err
		}, "reversal needs a job"},
		{"reversal unknown", func() error {
			_, err := s.Reverse(ctx, "j_ghost")
			return err
		}, "has no journal entry to reverse"},
		{"ensure member empty", func() error {
			return s.EnsureMember(ctx, "")
		}, "member needs a name"},
		{"elevate empty", func() error {
			return s.Elevate(ctx, "", "why")
		}, "elevate needs a member name"},
		{"elevate ghost", func() error {
			return s.Elevate(ctx, "ghost", "why")
		}, "no such member"},
		{"address change empty", func() error {
			return s.RecordAddress(ctx, "", "a@x")
		}, "address change needs a member"},
		{"address change empty address", func() error {
			return s.RecordAddress(ctx, "brin", "")
		}, "address change"},
		{"member facts empty", func() error {
			_, _, _, err := s.MemberFacts(ctx, "")
			return err
		}, "member facts needs a name"},
		{"admit growth empty", func() error {
			_, err := s.AdmitGrowth(ctx, "")
			return err
		}, "growth needs a member"},
		{"disable empty", func() error {
			_, _, _, _, err := s.DisableMember(ctx, "")
			return err
		}, "disable needs a member"},
		{"cosign empty", func() error {
			_, err := s.CosignInvitation(ctx, 1, "")
			return err
		}, "cosign"},
		{"mint empty code", func() error {
			_, err := s.MintInvitation(ctx, 1, "", wideNow)
			return err
		}, "mint"},
		{"proposals for empty", func() error {
			_, err := s.ProposalsFor(ctx, "")
			return err
		}, "proposals for"},
		{"invitations for empty", func() error {
			_, err := s.InvitationsFor(ctx, "")
			return err
		}, "invitations for"},
		{"sweep empty day", func() error {
			_, err := s.Sweep(ctx, SweepOpts{Interval: "24h0m0s"})
			return err
		}, "sweep needs an interval bucket"},
		{"sweep empty interval", func() error {
			_, err := s.Sweep(ctx, SweepOpts{Day: "2026-06-07T00:00:00Z"})
			return err
		}, "interval's word"},
		{"sweep opt-out empty", func() error {
			return s.SetSweepOptOut(ctx, "", "why")
		}, "opt-out needs a member"},
		{"sweep opt-out no reason", func() error {
			return s.SetSweepOptOut(ctx, "brin", "")
		}, "opt-out for brin needs a reason"},
		{"sweep opt-out ghost", func() error {
			return s.SetSweepOptOut(ctx, "ghost", "why")
		}, "no such member ghost"},
		{"sweep opt-in empty", func() error {
			return s.ClearSweepOptOut(ctx, "", "why")
		}, "opt-in needs a member"},
		{"sweep opt-in no reason", func() error {
			return s.ClearSweepOptOut(ctx, "cy", "")
		}, "opt-in for cy needs a reason"},
		{"sweep opt-in ghost", func() error {
			return s.ClearSweepOptOut(ctx, "ghost", "why")
		}, "no such member ghost"},
		{"snapshot empty dir", func() error {
			_, err := s.Snapshot(ctx, "")
			return err
		}, "snapshot needs a directory"},
		{"decide bad status", func() error {
			_, err := s.DecideProposal(
				ctx, "brin", "wide-8b-q4", "maybe", "why", "", wideNow,
			)
			return err
		}, "is not a decision"},
	}
	for _, n := range notes {
		err := n.run()
		if err == nil {
			t.Errorf("%s: accepted a broken argument", n.name)
			continue
		}
		if !strings.Contains(err.Error(), n.want) {
			t.Errorf("%s: refusal %q does not carry %q", n.name, err, n.want)
		}
	}
}

// TestStoreRefusesCorruptRows fails the reads' scans and timestamp
// parses: SQLite keeps any type in any column, so a corrupt row
// reaches the scan the schema says it cannot.
func TestStoreRefusesCorruptRows(t *testing.T) {
	ctx := context.Background()

	corrupts := []struct {
		name  string
		sql   string
		check func(*Store) error
	}{
		{"absence seen time",
			"UPDATE absence_seen SET last_seen = 5",
			func(s *Store) error {
				_, err := s.AbsenceSeen(ctx)
				return err
			}},
		{"absence episode time",
			"UPDATE absence_episodes SET mailed_at = 'never'",
			func(s *Store) error {
				_, _, err := s.AbsenceEpisode(ctx, "n_1", AbsenceNode)
				return err
			}},
		{"member created time",
			"UPDATE members SET created = 'never' WHERE name = 'brin'",
			func(s *Store) error {
				_, _, _, err := s.MemberFacts(ctx, "brin")
				return err
			}},
		{"genesis time",
			"UPDATE schema_migrations SET applied_at = 'never'",
			func(s *Store) error {
				_, err := s.Genesis(ctx)
				return err
			}},
		{"reliability bucket time",
			"UPDATE node_reliability SET bucket = 5",
			func(s *Store) error {
				_, err := s.ReliabilityLoad(ctx, wideNow)
				return err
			}},
		{"proposal files",
			"UPDATE model_proposals SET files = 'not json'",
			func(s *Store) error {
				_, err := s.PendingProposals(ctx)
				return err
			}},
	}
	for _, c := range corrupts {
		s := seededStore(t)
		if _, err := s.db.Exec(c.sql); err != nil {
			t.Fatalf("%s: corrupt: %v", c.name, err)
		}
		if err := c.check(s); err == nil {
			t.Errorf("%s: the corrupt row read cleanly", c.name)
		}
	}
}

// TestOpenRefusesGarbage: a file that is not a database refuses
// at the pragma read, not at the sql.Open call.
func TestOpenRefusesGarbage(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "garbage.db")
	if err := os.WriteFile(path, []byte("not a database"), 0o644); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if _, err := Open(ctx, path); err == nil {
		t.Fatal("a garbage file opened as a store")
	}

}

// TestOpenRefusesADeadContext: the pragmas and the box both ask the
// database questions, and a canceled context fails them at open.
func TestOpenRefusesADeadContext(t *testing.T) {
	dead, cancel := deadCtx()
	defer cancel()
	path := filepath.Join(t.TempDir(), "dead.db")
	if _, err := Open(dead, path); err == nil {
		t.Fatal("a dead context opened a store")
	}
}

// TestVerifyPragmasReadsOneDeadContext: the loop's read arm fails
// on a canceled context even on a healthy database.
func TestVerifyPragmasReadsOneDeadContext(t *testing.T) {
	s, _ := openInternal(t)
	dead, cancel := deadCtx()
	defer cancel()
	if err := verifyPragmas(dead, s.db); err == nil {
		t.Fatal("verifyPragmas read the pragmas through a dead context")
	}
}

// TestMigrateRefusesAWreckedMigrationsTable: the migration record
// is the one table migrate trusts, so a wrecked shape fails the
// read and a view refuses the record.
func TestMigrateRefusesAWreckedMigrationsTable(t *testing.T) {
	ctx := context.Background()

	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"DROP TABLE schema_migrations",
	); err != nil {
		t.Fatalf("drop migrations: %v", err)
	}
	if _, err := s.db.Exec(
		"CREATE TABLE schema_migrations (x)",
	); err != nil {
		t.Fatalf("wreck migrations: %v", err)
	}
	if err := s.migrate(ctx); err == nil {
		t.Fatal("migrate read a wrecked migrations table cleanly")
	}

	s2, _ := openInternal(t)
	if _, err := s2.db.Exec(
		"DROP TABLE schema_migrations",
	); err != nil {
		t.Fatalf("drop migrations: %v", err)
	}
	if _, err := s2.db.Exec(
		"CREATE VIEW schema_migrations AS " +
			"SELECT 1 AS version WHERE 1 = 0",
	); err != nil {
		t.Fatalf("view migrations: %v", err)
	}
	if err := s2.migrate(ctx); err == nil {
		t.Fatal("migrate recorded into a view cleanly")
	}
}

// TestMigrateRefusesADeadContext: the record write is the first
// statement a canceled context can still reach in a fresh store.
func TestMigrateRefusesADeadContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	ctx := context.Background()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.db.Exec("DROP TABLE schema_migrations"); err != nil {
		t.Fatalf("drop migrations: %v", err)
	}
	dead, cancel := deadCtx()
	defer cancel()
	if err := s.migrate(dead); err == nil {
		t.Fatal("migrate ran through a dead context")
	}
}

// TestWithTxSurfacesARollbackFault: the rollback's own error joins
// the closure's, unless the rollback failed because the tx was
// already done.
func TestWithTxSurfacesARollbackFault(t *testing.T) {
	s, _ := openInternal(t)
	ctx := context.Background()
	boom := errors.New("boom")
	err := s.WithTx(ctx, func(*queries.Queries) error {
		if err := s.db.Close(); err != nil {
			t.Fatalf("close pool: %v", err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx = %v; want the closure's boom", err)
	}
}

func validWidePropose() *protocol.ModelPropose {
	return &protocol.ModelPropose{
		Model:     "wide-8b-q4",
		Container: "gguf",
		Quant:     "q4_k_m",
		Context:   4096,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: "wide-8b-q4.gguf", SHA256: string(bytesOf('w')),
			Bytes: 1000,
		}},
	}
}

func reliabilityBucket() reliability.Bucket {
	return reliability.Bucket{
		Node: "n_1", Start: wideNow, AdvertisedMs: 1, OfferedMs: 1,
	}
}

var _ = errors.New
