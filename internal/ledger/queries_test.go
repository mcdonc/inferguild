package ledger

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
	"github.com/mcdonc/inferguild/internal/reliability"
	"github.com/mcdonc/inferguild/protocol"
)

// The generated query layer, driven once per function (issue #438):
// the read side through the Store wrappers the hall's CLI verbs
// call, the write side through the store methods that own the rows.
// The refusal arms run twice: a canceled context makes every query
// fail before it executes, and a corrupt row (SQLite stores any
// type in any column) makes every list's scan fail. The two arms
// no driver can reach after a successful query — rows.Close and
// rows.Err on materialized results — sit in the gate's exclusion
// list with the reason.

var wideNow = time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

// seedWide fills one store with a row of every kind the lists read.
func seedWide(t *testing.T) *Store {
	ctx := context.Background()
	t.Helper()
	s, _ := openInternal(t)
	for _, m := range []string{"ada", "brin", "cy"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := s.Append(ctx, Entry{
		Debit: "ada", Credit: "brin", Groats: 100, Kind: "earn",
		Job: "j_1", Node: "n_1", Model: "m_1",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.InsertMetered(ctx, Metered{
		Job: "j_1", Member: "brin", Node: "n_1", Model: "m_1",
		Prompt: 10, Output: 20, Token: "app", Created: "2026-06-07",
	}); err != nil {
		t.Fatalf("InsertMetered: %v", err)
	}
	if err := s.InsertMetered(ctx, Metered{
		Job: "j_2", Member: "brin", Node: "n_1", Model: "m_1",
		Prompt: 1, Output: 2, Sharpened: true,
	}); err != nil {
		t.Fatalf("InsertMetered flagged: %v", err)
	}
	inv, err := s.DraftInvitation(
		ctx, "cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(ctx, inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	minted, err := s.MintInvitation(
		ctx, inv.ID, "inv_WIDE", time.Now().Add(time.Hour),
	)
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if err := s.GrantRedeemed(ctx, minted.ID, "cy", "wide_hash", 0); err != nil {
		t.Fatalf("GrantRedeemed: %v", err)
	}
	if err := s.q.InsertNodeTokenIfAbsent(ctx,
		queries.InsertNodeTokenIfAbsentParams{
			NodeID: "n_1", Token: "ntok_wide", Member: "brin",
			Issued: formatTS(wideNow),
		}); err != nil {
		t.Fatalf("InsertNodeTokenIfAbsent: %v", err)
	}
	if err := s.SetDrawCap(ctx, "brin", 500, "seed"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	if err := s.SetSweepOptOut(ctx, "cy", "away"); err != nil {
		t.Fatalf("SetSweepOptOut: %v", err)
	}
	if _, err := s.Sweep(ctx, SweepOpts{
		Day: SweepDay(wideNow, 24*time.Hour), Interval: "24h0m0s",
		SliceBP: 1000, Now: wideNow,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if err := s.SetAbsenceSeen(ctx, "n_1", "m_1", wideNow); err != nil {
		t.Fatalf("SetAbsenceSeen: %v", err)
	}
	if err := s.SetAbsenceEpisode(ctx, AbsenceEpisode{
		Subject: "n_1", Kind: AbsenceNode, Detail: "seed",
		OpenedAt: wideNow, MailedAt: wideNow,
	}); err != nil {
		t.Fatalf("SetAbsenceEpisode: %v", err)
	}
	if err := s.ReliabilitySave(ctx, reliability.Bucket{
		Node: "n_1", Start: wideNow, AdvertisedMs: 1, OfferedMs: 1,
	}); err != nil {
		t.Fatalf("ReliabilitySave: %v", err)
	}
	if err := s.AddMemberEvent(ctx, "brin", "flagged", "seed"); err != nil {
		t.Fatalf("AddMemberEvent: %v", err)
	}
	if err := s.RecordAddress(ctx, "brin", "brin@example.com"); err != nil {
		t.Fatalf("RecordAddress: %v", err)
	}
	if err := s.Elevate(ctx, "brin", "seed"); err != nil {
		t.Fatalf("Elevate: %v", err)
	}
	if _, _, err := s.ProposeModel(ctx, "brin", "n_1", &protocol.ModelPropose{
		Model:     "wide-8b-q4",
		Container: "gguf",
		Quant:     "q4_k_m",
		Context:   4096,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: "wide-8b-q4.gguf", SHA256: seedSHA('w'), Bytes: 1000,
		}},
	}, 0, 0, wideNow); err != nil {
		t.Fatalf("ProposeModel: %v", err)
	}
	return s
}

func seedSHA(c byte) string { return string(bytesOf(c)) }

func bytesOf(c byte) []byte {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return b
}

func TestQueriesReadThroughTheStore(t *testing.T) {
	ctx := context.Background()
	s := seedWide(t)

	calls := []struct {
		name string
		run  func() error
	}{
		{"members", func() error { _, err := s.Members(ctx); return err }},
		{"guild members", func() error {
			_, err := s.GuildMembers(ctx)
			return err
		}},
		{"entries", func() error { _, err := s.Entries(ctx); return err }},
		{"entries for", func() error {
			_, err := s.EntriesFor(ctx, "brin", 10)
			return err
		}},
		{"replay", func() error {
			_, err := s.ReplayBalances(ctx)
			return err
		}},
		{"events", func() error { _, err := s.Events(ctx, "brin"); return err }},
		{"earnings", func() error { _, err := s.Earnings(ctx, "brin"); return err }},
		{"leaderboard", func() error {
			_, err := s.Leaderboard(ctx, 24*time.Hour, wideNow)
			return err
		}},
		{"draw caps", func() error { _, err := s.DrawCaps(ctx); return err }},
		{"sweep logs", func() error { _, err := s.SweepLogs(ctx); return err }},
		{"sweep opt-outs", func() error {
			_, err := s.SweepOptOuts(ctx)
			return err
		}},
		{"absence seen", func() error {
			_, err := s.AbsenceSeen(ctx)
			return err
		}},
		{"absence episodes", func() error {
			_, err := s.AbsenceEpisodes(ctx)
			return err
		}},
		{"flagged jobs", func() error {
			_, err := s.FlaggedJobs(ctx)
			return err
		}},
		{"proposals for", func() error {
			_, err := s.ProposalsFor(ctx, "brin")
			return err
		}},
		{"pending proposals", func() error {
			_, err := s.PendingProposals(ctx)
			return err
		}},
		{"pending proposals for model", func() error {
			_, err := s.PendingProposalsForModel(ctx, "wide-8b-q4")
			return err
		}},
		{"invitations", func() error {
			_, err := s.Invitations(ctx)
			return err
		}},
		{"invitations for", func() error {
			_, err := s.InvitationsFor(ctx, "ada")
			return err
		}},
		{"pending invitations", func() error {
			_, err := s.PendingInvitations(ctx)
			return err
		}},
		{"grants", func() error { _, err := s.Grants(ctx); return err }},
		{"metered", func() error { _, err := s.Metered(ctx, "j_1"); return err }},
		{"max job num", func() error { _, err := s.MaxJobNum(ctx); return err }},
		{"all node tokens", func() error {
			_, err := s.q.AllNodeTokens(ctx)
			return err
		}},
		{"node tokens", func() error {
			_, err := s.q.ListNodeTokens(ctx)
			return err
		}},
		{"node tokens by member", func() error {
			_, err := s.q.NodeTokensByMember(ctx, "brin")
			return err
		}},
		{"last seen for nodes", func() error {
			_, err := s.q.LastSeenForNodes(ctx, "brin")
			return err
		}},
		{"journal for member", func() error {
			_, err := s.q.ListJournalForMember(ctx,
				queries.ListJournalForMemberParams{
					Debit: "ada", Credit: "brin", Limit: 10,
				})
			return err
		}},
		{"proposals for member", func() error {
			_, err := s.q.ListModelProposalsForMember(ctx, "brin")
			return err
		}},
		{"leaderboard released", func() error {
			_, err := s.q.LeaderboardReleased(ctx,
				queries.LeaderboardReleasedParams{
					Ts: formatTS(wideNow), Ts_2: formatTS(wideNow),
				})
			return err
		}},
	}
	for _, c := range calls {
		if err := c.run(); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// The write side of the generated layer: the deletes and binds the
// credential stores and the hall's verbs drive, each run once
// against the seeded store.
func TestQueriesWriteThroughTheStore(t *testing.T) {
	ctx := context.Background()
	s := seedWide(t)

	if _, err := s.q.BindNodeToken(ctx, queries.BindNodeTokenParams{
		Member: "cy", NodeID: "n_1",
	}); err != nil {
		t.Errorf("BindNodeToken: %v", err)
	}
	if _, err := s.q.DeleteApiKey(ctx, "wide_hash"); err != nil {
		t.Errorf("DeleteApiKey: %v", err)
	}
	if _, err := s.q.DeleteApiKeyByLabel(ctx,
		queries.DeleteApiKeyByLabelParams{Member: "brin", Label: "app"},
	); err != nil {
		t.Errorf("DeleteApiKeyByLabel: %v", err)
	}
	if _, err := s.q.DeleteApiKeysByMember(ctx, "brin"); err != nil {
		t.Errorf("DeleteApiKeysByMember: %v", err)
	}
	if _, err := s.q.DeleteMemberToken(ctx, "wide_hash"); err != nil {
		t.Errorf("DeleteMemberToken: %v", err)
	}
	if _, err := s.q.DeleteMemberTokensByMember(ctx, "cy"); err != nil {
		t.Errorf("DeleteMemberTokensByMember: %v", err)
	}
	if _, err := s.q.DeleteNodeToken(ctx, "n_1"); err != nil {
		t.Errorf("DeleteNodeToken: %v", err)
	}
	if _, err := s.q.DeleteNodeTokensByMember(ctx, "brin"); err != nil {
		t.Errorf("DeleteNodeTokensByMember: %v", err)
	}
	if _, err := s.q.DeleteReliabilityBucketsBefore(ctx,
		formatTS(wideNow.Add(time.Second)),
	); err != nil {
		t.Errorf("DeleteReliabilityBucketsBefore: %v", err)
	}
	if _, err := s.q.DeleteSweepOptOut(ctx, "cy"); err != nil {
		t.Errorf("DeleteSweepOptOut: %v", err)
	}
	if _, err := s.q.DeleteAbsenceSeenModel(ctx,
		queries.DeleteAbsenceSeenModelParams{Node: "n_1", Model: "m_1"},
	); err != nil {
		t.Errorf("DeleteAbsenceSeenModel: %v", err)
	}
	if _, err := s.q.ClearMemberDisabled(ctx, "brin"); err != nil {
		t.Errorf("ClearMemberDisabled: %v", err)
	}
	if _, err := s.q.ElevateMember(ctx, queries.ElevateMemberParams{
		Elevated: "2026-06-07T00:00:00Z", Name: "brin",
	}); err != nil {
		t.Errorf("ElevateMember: %v", err)
	}
	if _, _, _, _, err := s.DisableMember(ctx, "cy"); err != nil {
		t.Errorf("DisableMember: %v", err)
	}
}

// Every generated query's execution refusal: a canceled context
// fails the query before the driver runs it, which is how the hall
// sees a shutdown mid-verb.
func TestQueriesRefuseADeadContext(t *testing.T) {
	s := seedWide(t)
	dead, cancel := context.WithCancel(context.Background())
	cancel()

	calls := []struct {
		name string
		run  func() error
	}{
		{"all node tokens", func() error {
			_, err := s.q.AllNodeTokens(dead)
			return err
		}},
		{"bind node token", func() error {
			_, err := s.q.BindNodeToken(dead, queries.BindNodeTokenParams{})
			return err
		}},
		{"clear disabled", func() error {
			_, err := s.q.ClearMemberDisabled(dead, "brin")
			return err
		}},
		{"delete absence seen model", func() error {
			_, err := s.q.DeleteAbsenceSeenModel(dead,
				queries.DeleteAbsenceSeenModelParams{})
			return err
		}},
		{"delete api key", func() error {
			_, err := s.q.DeleteApiKey(dead, "x")
			return err
		}},
		{"delete api key by label", func() error {
			_, err := s.q.DeleteApiKeyByLabel(dead,
				queries.DeleteApiKeyByLabelParams{})
			return err
		}},
		{"delete api keys by member", func() error {
			_, err := s.q.DeleteApiKeysByMember(dead, "brin")
			return err
		}},
		{"delete member token", func() error {
			_, err := s.q.DeleteMemberToken(dead, "x")
			return err
		}},
		{"delete member tokens by member", func() error {
			_, err := s.q.DeleteMemberTokensByMember(dead, "brin")
			return err
		}},
		{"delete node token", func() error {
			_, err := s.q.DeleteNodeToken(dead, "n_1")
			return err
		}},
		{"delete node tokens by member", func() error {
			_, err := s.q.DeleteNodeTokensByMember(dead, "brin")
			return err
		}},
		{"delete reliability before", func() error {
			_, err := s.q.DeleteReliabilityBucketsBefore(dead, "x")
			return err
		}},
		{"delete sweep opt-out", func() error {
			_, err := s.q.DeleteSweepOptOut(dead, "cy")
			return err
		}},
		{"elevate member", func() error {
			_, err := s.q.ElevateMember(dead, queries.ElevateMemberParams{})
			return err
		}},
		{"granted invitations", func() error {
			_, err := s.q.GrantedInvitations(dead)
			return err
		}},
		{"last seen for nodes", func() error {
			_, err := s.q.LastSeenForNodes(dead, "brin")
			return err
		}},
		{"leaderboard released", func() error {
			_, err := s.q.LeaderboardReleased(dead,
				queries.LeaderboardReleasedParams{})
			return err
		}},
		{"list absence episodes", func() error {
			_, err := s.q.ListAbsenceEpisodes(dead)
			return err
		}},
		{"list absence seen", func() error {
			_, err := s.q.ListAbsenceSeen(dead)
			return err
		}},
		{"list draw caps", func() error {
			_, err := s.q.ListDrawCaps(dead)
			return err
		}},
		{"list flagged jobs", func() error {
			_, err := s.q.ListFlaggedJobs(dead)
			return err
		}},
		{"list invitations", func() error {
			_, err := s.q.ListInvitations(dead)
			return err
		}},
		{"list invitations for", func() error {
			_, err := s.q.ListInvitationsFor(dead,
				queries.ListInvitationsForParams{})
			return err
		}},
		{"list journal", func() error {
			_, err := s.q.ListJournal(dead)
			return err
		}},
		{"list journal for member", func() error {
			_, err := s.q.ListJournalForMember(dead,
				queries.ListJournalForMemberParams{Limit: 1})
			return err
		}},
		{"list member events", func() error {
			_, err := s.q.ListMemberEvents(dead, "brin")
			return err
		}},
		{"list members", func() error {
			_, err := s.q.ListMembers(dead)
			return err
		}},
		{"list proposals for member", func() error {
			_, err := s.q.ListModelProposalsForMember(dead, "brin")
			return err
		}},
		{"list node tokens", func() error {
			_, err := s.q.ListNodeTokens(dead)
			return err
		}},
		{"list pending invitations", func() error {
			_, err := s.q.ListPendingInvitations(dead)
			return err
		}},
		{"list pending proposals", func() error {
			_, err := s.q.ListPendingModelProposals(dead)
			return err
		}},
		{"list pending proposals for model", func() error {
			_, err := s.q.ListPendingModelProposalsForModel(dead, "m")
			return err
		}},
		{"list reliability buckets", func() error {
			_, err := s.q.ListReliabilityBuckets(dead, "2026-06-07")
			return err
		}},
		{"list sweep logs", func() error {
			_, err := s.q.ListSweepLogs(dead)
			return err
		}},
		{"list sweep opt-outs", func() error {
			_, err := s.q.ListSweepOptOuts(dead)
			return err
		}},
		{"node tokens by member", func() error {
			_, err := s.q.NodeTokensByMember(dead, "brin")
			return err
		}},
		{"replay journal", func() error {
			_, err := s.q.ReplayJournal(dead)
			return err
		}},
		{"set member disabled", func() error {
			_, err := s.q.SetMemberDisabled(dead, queries.SetMemberDisabledParams{})
			return err
		}},
	}
	for _, c := range calls {
		if err := c.run(); err == nil {
			t.Errorf("%s: the dead context reached no query", c.name)
		}
	}
}

// Every list's scan refusal: SQLite keeps any type in any column,
// so a corrupt row makes the scan fail where the types say it
// cannot. The append-only tables (journal, sweep_log) take their
// corrupt row as a fresh insert; the mutable ones take an update.
func TestQueriesRefuseACorruptRow(t *testing.T) {
	ctx := context.Background()

	corrupts := []struct {
		name string
		sql  string
		read func(*Store) error
	}{
		{"draw caps", "UPDATE draw_cap SET cap = 'NaN'",
			func(s *Store) error { _, err := s.DrawCaps(ctx); return err }},
		{"sweep logs", "INSERT INTO sweep_log (day, ts, interval, " +
			"slice_bp, keep_back, members, groats) " +
			"VALUES ('bad', 'bad', 'bad', 'NaN', 0, 0, 0)",
			func(s *Store) error { _, err := s.SweepLogs(ctx); return err }},
		{"absence episodes",
			"UPDATE absence_episodes SET opened_at = 5",
			func(s *Store) error {
				_, err := s.AbsenceEpisodes(ctx)
				return err
			}},
		{"journal", "INSERT INTO journal (ts, debit, credit, groats, " +
			"kind) VALUES ('2026-06-07', 'ada', 'brin', 'NaN', 'earn')",
			func(s *Store) error { _, err := s.Entries(ctx); return err }},
	}
	for _, c := range corrupts {
		s := seedWide(t)
		if _, err := s.db.Exec(c.sql); err != nil {
			t.Fatalf("%s: corrupt: %v", c.name, err)
		}
		if err := c.read(s); err == nil {
			t.Errorf("%s: the corrupt row scanned cleanly", c.name)
		}
	}
}

var _ = sql.NullString{}
