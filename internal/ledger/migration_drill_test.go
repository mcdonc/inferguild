package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The migration drill (issue #363): seed data at every schema
// version, migrate up through the real Open, and verify the numbers
// replay. It is the restore drill's pattern — seed, restore, replay-
// check — applied one version at a time across the whole migration
// catalog, because a ledger in the wild is never born at the latest
// version: it is ten releases old, holding rows whose columns arrived
// after the rows did, and every migration in the chain has to carry
// them through intact.
//
// The drill seeds each version with the data that version's schema
// can hold — the voided entry from v3, the note from v13, the grant's
// fingerprint under its v7 name and its v9 name — then restores the
// snapshot (Restore opens the copy, which is where an old snapshot's
// migrations land) and checks, through the store's own surfaces:
// the journal replays to the seed's arithmetic, the projection
// agrees with the replay, the metered rows keep their version-era
// fields, the renamed fingerprint survives the rename, the box comes
// home flagged, and the disciplines the migrations could have broken
// — the append-only triggers, the per-job index — still refuse.

// The drill's fixed clock: every seeded row carries one of these,
// so a replay's order and a migration's recorded times are stable.
const (
	drillT0    = "2024-01-01T00:00:00.000000000Z"
	drillT1    = "2024-01-02T00:00:00.000000000Z"
	drillT2    = "2024-01-03T00:00:00.000000000Z"
	drillTElev = "2024-01-01T12:00:00.000000000Z"
)

// drillEntries is the journal the drill seeds at version v, in
// insertion order — the core spend and earn at every version, the
// voided entry from v3, the noted gift from v13. The IDs are the
// AUTOINCREMENT sequence the seed produces.
func drillEntries(v int) []Entry {
	entries := []Entry{
		{ID: 1, Debit: "alice", Credit: "bob", Groats: 30, Kind: "spend",
			Job: "drill-j1", Node: "n_1", Model: "m1"},
		{ID: 2, Debit: "bob", Credit: "alice", Groats: 12, Kind: "earn",
			Job: "drill-j2", Node: "n_1", Model: "m1"},
	}
	if v >= 3 {
		entries = append(entries, Entry{
			ID: 3, Debit: "alice", Credit: "bob", Groats: 7, Kind: "void",
			Job: "drill-j3", Node: "n_1", Model: "m1", Voided: true,
		})
	}
	if v >= 13 {
		entries = append(entries, Entry{
			ID: 4, Debit: "bob", Credit: "alice", Groats: 5, Kind: "gift",
			Note: "for the drill",
		})
	}
	return entries
}

// drillReplay is the arithmetic ReplayBalances must reproduce: the
// debit stands, the credit lands unless the entry is voided.
func drillReplay(entries []Entry) map[string]int64 {
	out := make(map[string]int64, 2)
	for _, e := range entries {
		out[e.Debit] -= e.Groats
		if !e.Voided {
			out[e.Credit] += e.Groats
		}
	}
	return out
}

func drillPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func drillPtr(n int64) *int64 { return &n }

// seedVersionedStore builds a ledger at schema version v and seeds
// it with drill data the version's schema can hold. The seed runs
// through a plain connection carrying the store's foreign-key and
// trigger pragmas but no WAL: the file is whole when the connection
// closes, so Restore can copy it as a snapshot.
func seedVersionedStore(t *testing.T, v int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), fmt.Sprintf("v%d.db", v))
	dsn := "file:" + path +
		"?_pragma=foreign_keys(1)&_pragma=recursive_triggers(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open v%d seed: %v", v, err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for i := 0; i < v; i++ {
		if _, err := db.Exec(migrations[i]); err != nil {
			t.Fatalf("apply migration v%d: %v", i+1, err)
		}
		if _, err := db.Exec(
			"INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
			i+1, drillT0,
		); err != nil {
			t.Fatalf("record migration v%d: %v", i+1, err)
		}
	}
	seedDrillData(t, db, v)
	return path
}

// seedDrillData plants the rows every version can hold, plus each
// version's own arrivals.
func seedDrillData(t *testing.T, db *sql.DB, v int) {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("seed v%d: %s: %v", v, query, err)
		}
	}

	// members. The box's mark arrives at v14 and the drill seeds the
	// pre-#264 shape — the box row, unflagged — so the upgrade also
	// pins ensureBox's repair. The disabled mark arrives at v18.
	if v >= 14 {
		exec(`INSERT INTO members (name, created, system)
			VALUES ('common-box', ?, 0)`, drillT0)
	}
	if v >= 18 {
		exec(`INSERT INTO members (name, created, disabled)
			VALUES ('zed', ?, ?)`, drillT0, drillT1)
	}
	if v >= 4 {
		exec(`INSERT INTO members (name, created, elevated)
			VALUES ('alice', ?, ?)`, drillT0, drillTElev)
		exec(`INSERT INTO members (name, created, elevated)
			VALUES ('bob', ?, '')`, drillT0)
	} else {
		exec(`INSERT INTO members (name, created) VALUES ('alice', ?)`, drillT0)
		exec(`INSERT INTO members (name, created) VALUES ('bob', ?)`, drillT0)
	}

	exec(`INSERT INTO floors (member, groats) VALUES ('alice', -500)`)
	exec(`INSERT INTO floors (member, groats) VALUES ('bob', -100)`)

	// The journal: the voided column arrives at v3, the note at v13.
	insertEntry := func(ts, debit, credit string, groats int64,
		kind, job, node, model string, voided int, note string,
	) {
		cols := []string{"ts", "debit", "credit", "groats", "kind",
			"job", "node", "model"}
		args := []any{ts, debit, credit, groats, kind, job, node, model}
		if v >= 3 {
			cols, args = append(cols, "voided"), append(args, voided)
		}
		if v >= 13 {
			cols, args = append(cols, "note"), append(args, note)
		}
		exec(fmt.Sprintf("INSERT INTO journal (%s) VALUES (%s)",
			strings.Join(cols, ", "), drillPlaceholders(len(args))), args...)
	}
	insertEntry(drillT0, "alice", "bob", 30, "spend", "drill-j1",
		"n_1", "m1", 0, "")
	insertEntry(drillT0, "bob", "alice", 12, "earn", "drill-j2",
		"n_1", "m1", 0, "")
	if v >= 3 {
		insertEntry(drillT1, "alice", "bob", 7, "void", "drill-j3",
			"n_1", "m1", 1, "")
	}
	if v >= 13 {
		insertEntry(drillT1, "bob", "alice", 5, "gift", "", "", "",
			0, "for the drill")
	}

	// The metered rows: drill-m1, a live job with a node report, and
	// drill-m2, a dead one. sharpened arrives at v3, token at v6,
	// node_cached at v12 — the dead job never grows a report.
	insertMetered := func(job, member string, prompt, output int64,
		nodePrompt, nodeOutput any, sharpened int, token string, nodeCached any,
	) {
		cols := []string{"job", "member", "node", "model", "prompt", "output",
			"node_prompt", "node_output"}
		args := []any{job, member, "n_1", "m1", prompt, output,
			nodePrompt, nodeOutput}
		if v >= 3 {
			cols, args = append(cols, "sharpened"), append(args, sharpened)
		}
		if v >= 6 {
			cols, args = append(cols, "token"), append(args, token)
		}
		if v >= 12 {
			cols, args = append(cols, "node_cached"), append(args, nodeCached)
		}
		cols, args = append(cols, "created"), append(args, drillT0)
		exec(fmt.Sprintf("INSERT INTO metered_jobs (%s) VALUES (%s)",
			strings.Join(cols, ", "), drillPlaceholders(len(args))), args...)
	}
	sharpened, token := 0, ""
	if v >= 3 {
		sharpened = 1
	}
	if v >= 6 {
		token = "drill-key"
	}
	var cached any
	if v >= 12 {
		cached = int64(15)
	}
	insertMetered("drill-m1", "alice", 100, 20, int64(90), int64(22),
		sharpened, token, cached)
	insertMetered("drill-m2", "bob", 5, 1, nil, nil, 0, "", nil)

	// The invitation: a minted, granted-shaped row. The fingerprint
	// column arrives as key_hash at v7 and is renamed token_hash at
	// v9 — the value survives the rename untouched, and the drill checks
	// it does after the upgrade.
	if v >= 4 {
		switch {
		case v >= 9:
			exec(`INSERT INTO invitations
				(invitee, email, reason, sponsor, cosigner, status, code,
				 drafted_at, cosigned_at, minted_at, expires, token_hash)
				VALUES ('carol', 'carol@example.com', 'the drill', 'alice',
				 'bob', 'minted', 'DRILL-CODE', ?, ?, ?, ?, ?)`,
				drillT0, drillT1, drillT1, drillT2, "drill-token-hash")
		case v >= 7:
			exec(`INSERT INTO invitations
				(invitee, email, reason, sponsor, cosigner, status, code,
				 drafted_at, cosigned_at, minted_at, expires, key_hash)
				VALUES ('carol', 'carol@example.com', 'the drill', 'alice',
				 'bob', 'minted', 'DRILL-CODE', ?, ?, ?, ?, ?)`,
				drillT0, drillT1, drillT1, drillT2, "drill-token-hash")
		default:
			exec(`INSERT INTO invitations
				(invitee, email, reason, sponsor, cosigner, status, code,
				 drafted_at, cosigned_at, minted_at, expires)
				VALUES ('carol', 'carol@example.com', 'the drill', 'alice',
				 'bob', 'minted', 'DRILL-CODE', ?, ?, ?, ?)`,
				drillT0, drillT1, drillT1, drillT2)
		}
		exec(`INSERT INTO member_events (ts, member, kind, detail)
			VALUES (?, 'alice', 'elevate', 'the drill')`, drillT0)
	}

	if v >= 5 {
		// The declared facts (#538) arrive at v21; every earlier row
		// reads as zero, the honest unstated value.
		cols := `(member, node, model, container, quant, context, engine,
			files, proposed_at`
		args := []any{"alice", "n_1", "drill-model", "drill-container", "q4",
			4096, "drill-engine", "[]", drillT0}
		if v >= 21 {
			cols += ", params, vram_total_mb"
			args = append(args, 14000000000, 49152)
		}
		exec(fmt.Sprintf(`INSERT INTO model_proposals %s)
			VALUES (%s)`, cols, drillPlaceholders(len(args))), args...)
	}

	if v >= 8 {
		exec(`INSERT INTO absence_seen (node, model, last_seen)
			VALUES ('n_1', '', ?)`, drillT0)
		exec(`INSERT INTO absence_seen (node, model, last_seen)
			VALUES ('n_1', 'm1', ?)`, drillT0)
		exec(`INSERT INTO absence_episodes (subject, kind, detail, opened_at,
			mailed_at) VALUES ('n_1', 'node', '', ?, '')`, drillT0)
		exec(`INSERT INTO absence_owner_mail (member, day)
			VALUES ('alice', '2024-01-01')`)
	}

	if v >= 10 {
		exec(`INSERT INTO member_tokens (token_hash, member, issued)
			VALUES ('drill-tok-hash', 'alice', ?)`, drillT0)
		exec(`INSERT INTO api_keys (token_hash, member, label, issued)
			VALUES ('drill-key-hash', 'alice', 'drill-label', ?)`, drillT0)
		exec(`INSERT INTO node_tokens (node_id, token, member, issued)
			VALUES ('n_1', 'drill-node-token', 'alice', ?)`, drillT0)
	}
	if v >= 11 {
		exec(`INSERT INTO credstore_seeds (store, seeded)
			VALUES ('member-tokens', ?)`, drillT0)
	}

	if v >= 15 {
		exec(`INSERT INTO sweep_log (day, ts, interval, slice_bp, keep_back,
			members, groats) VALUES ('2024-01-01', ?, '24h', 100, 200, 2, 30)`,
			drillT0)
		exec(`INSERT INTO sweep_opt_out (member, decided)
			VALUES ('bob', ?)`, drillT0)
	}
	if v >= 16 {
		exec(`INSERT INTO draw_cap (member, cap, decided)
			VALUES ('alice', 100, ?)`, drillT0)
	}
	if v >= 17 {
		exec(`INSERT INTO node_reliability (node, bucket, advertised_ms,
			offered_ms, completed, interrupted, transitions)
			VALUES ('n_1', ?, 60000, 30000, 3, 1, 2)`, drillT0)
	}
}

// TestMigrationDrill runs the drill at every schema version: seed
// the version's data, restore the snapshot (the copy's migrations
// land at Restore's open), and verify the numbers replay through the
// store's own surfaces.
func TestMigrationDrill(t *testing.T) {
	ctx := context.Background()
	for v := 1; v <= len(migrations); v++ {
		t.Run(fmt.Sprintf("v%d", v), func(t *testing.T) {
			snap := seedVersionedStore(t, v)
			dest := filepath.Join(t.TempDir(), "restored.db")
			if err := Restore(ctx, snap, dest); err != nil {
				t.Fatalf("Restore v%d snapshot: %v", v, err)
			}
			s, err := Open(ctx, dest)
			if err != nil {
				t.Fatalf("Open restored v%d store: %v", v, err)
			}
			t.Cleanup(func() { _ = s.Close() })
			verifyDrill(t, s, v)
		})
	}
}

// verifyDrill checks a store migrated from version v: the journal
// replays to the seed's arithmetic, every surface reads the seeded
// rows back intact, and the disciplines survive the migrations.
func verifyDrill(t *testing.T, s *Store, v int) {
	ctx := context.Background()
	t.Helper()
	appliedOnce(s, t)

	var ok string
	if err := s.db.QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil ||
		ok != "ok" {
		t.Fatalf("integrity_check = %q, %v; want ok", ok, err)
	}

	// The journal replays: entries intact field-for-field, the
	// projection agreeing with the replay per member, and the box
	// holding nothing.
	want := drillEntries(v)
	got, err := s.Entries(ctx)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("journal holds %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry #%d = %+v, want %+v", i+1, got[i], want[i])
		}
	}
	bals, err := s.ReplayBalances(ctx)
	if err != nil {
		t.Fatalf("ReplayBalances: %v", err)
	}
	wantBals := drillReplay(want)
	if !maps.Equal(bals, wantBals) {
		t.Fatalf("replay = %v, want %v", bals, wantBals)
	}
	for m, wantBal := range wantBals {
		gotBal, err := s.Balance(ctx, m)
		if err != nil {
			t.Fatalf("Balance(%s): %v", m, err)
		}
		if gotBal != wantBal {
			t.Fatalf("Balance(%s) = %d, want %d", m, gotBal, wantBal)
		}
	}
	if bal, err := s.Balance(ctx, BoxMember); err != nil || bal != 0 {
		t.Fatalf("Balance(%s) = %d, %v; want 0", BoxMember, bal, err)
	}

	// The metered rows keep their version-era fields: the report on
	// the live job, none on the dead one, and the review flag only
	// where v3 seeded it.
	wantM1 := Metered{
		Job: "drill-m1", Member: "alice", Node: "n_1", Model: "m1",
		Prompt: 100, Output: 20, NodePrompt: drillPtr(90),
		NodeOutput: drillPtr(22), Created: drillT0,
	}
	if v >= 3 {
		wantM1.Sharpened = true
	}
	if v >= 6 {
		wantM1.Token = "drill-key"
	}
	if v >= 12 {
		wantM1.NodeCached = drillPtr(15)
	}
	m1, err := s.Metered(ctx, "drill-m1")
	if err != nil || m1 == nil {
		t.Fatalf("Metered(drill-m1) = %v, %v; want the seeded row", m1, err)
	}
	// The comparison is DeepEqual, not =+: the report fields are
	// pointers, and pointer identity says nothing about the number.
	if !reflect.DeepEqual(*m1, wantM1) {
		t.Fatalf("metered drill-m1 = %+v, want %+v", *m1, wantM1)
	}
	wantM2 := Metered{
		Job: "drill-m2", Member: "bob", Node: "n_1", Model: "m1",
		Prompt: 5, Output: 1, Created: drillT0,
	}
	m2, err := s.Metered(ctx, "drill-m2")
	if err != nil || m2 == nil {
		t.Fatalf("Metered(drill-m2) = %v, %v; want the seeded row", m2, err)
	}
	if !reflect.DeepEqual(*m2, wantM2) {
		t.Fatalf("metered drill-m2 = %+v, want %+v", *m2, wantM2)
	}
	flagged, err := s.FlaggedJobs(ctx)
	if err != nil {
		t.Fatalf("FlaggedJobs: %v", err)
	}
	if (len(flagged) == 1) != (v >= 3) ||
		(v >= 3 && (len(flagged) != 1 || flagged[0].Job != "drill-m1")) {
		t.Fatalf("FlaggedJobs = %+v; want drill-m1 flagged from v3", flagged)
	}

	// The invitation: the lifecycle intact and the fingerprint
	// riding the v7→v9 rename.
	if v >= 4 {
		inv, err := s.InvitationByCode(ctx, "DRILL-CODE")
		if err != nil || inv == nil {
			t.Fatalf("InvitationByCode = %v, %v; want the seeded invitation",
				inv, err)
		}
		wantInv := Invitation{
			ID: 1, Invitee: "carol", Email: "carol@example.com",
			Reason: "the drill", Sponsor: "alice", Cosigner: "bob",
			Status: "minted", Code: "DRILL-CODE", DraftedAt: drillT0,
			CosignedAt: drillT1, MintedAt: drillT1, Expires: drillT2,
		}
		if v >= 7 {
			wantInv.TokenHash = "drill-token-hash"
		}
		if *inv != wantInv {
			t.Fatalf("invitation = %+v, want %+v", *inv, wantInv)
		}
		evts, err := s.Events(ctx, "alice")
		if err != nil || len(evts) != 1 ||
			evts[0].TS != drillT0 || evts[0].Kind != "elevate" ||
			evts[0].Detail != "the drill" {
			t.Fatalf("Events(alice) = %+v, %v; want the elevation", evts, err)
		}
		r, err := s.q.GetMember(context.Background(), "alice")
		if err != nil || r.Elevated != drillTElev {
			t.Fatalf("alice elevated = %q, %v; want the mark through",
				r.Elevated, err)
		}
	}

	// The box: one row, flagged — the unflagged #264-era seed comes
	// home flagged by every open's ensureBox.
	var boxes int
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM members WHERE name = ?", BoxMember,
	).Scan(&boxes); err != nil || boxes != 1 {
		t.Fatalf("box rows = %d, %v; want exactly 1", boxes, err)
	}
	if sys, err := s.IsSystem(ctx, BoxMember); err != nil || !sys {
		t.Fatalf("IsSystem(%s) = %v, %v; want true", BoxMember, sys, err)
	}

	// The cap's count: alice and bob. The box is system, and zed —
	// from v18 — is disabled and counts nowhere.
	if n, err := s.MemberCount(ctx); err != nil || n != 2 {
		t.Fatalf("MemberCount = %d, %v; want 2", n, err)
	}
	if v >= 18 {
		if grows, err := s.AdmitGrowth(ctx, "zed"); err != nil || !grows {
			t.Fatalf("AdmitGrowth(zed) = %v, %v; want true — a disabled "+
				"member re-admits", grows, err)
		}
		if grows, err := s.AdmitGrowth(ctx, "alice"); err != nil || grows {
			t.Fatalf("AdmitGrowth(alice) = %v, %v; want false — she counts",
				grows, err)
		}
		if bal, err := s.Balance(ctx, "zed"); err != nil || bal != 0 {
			t.Fatalf("Balance(zed) = %d, %v; want 0 — no journal entry names zed",
				bal, err)
		}
		r, err := s.q.GetMember(context.Background(), "zed")
		if err != nil || r.Disabled != drillT1 {
			t.Fatalf("zed disabled = %q, %v; want the mark standing",
				r.Disabled, err)
		}
	}

	if g, ok, err := s.Floor(ctx, "alice"); err != nil || !ok || g != -500 {
		t.Fatalf("Floor(alice) = %d, %v, %v; want -500", g, ok, err)
	}

	if v >= 16 {
		caps, err := s.DrawCaps(ctx)
		if err != nil || len(caps) != 1 ||
			caps[0].Member != "alice" || caps[0].Cap != 100 ||
			caps[0].Decided != drillT0 {
			t.Fatalf("DrawCaps = %+v, %v; want alice's cap through", caps, err)
		}
	}
	if v >= 17 {
		buckets, err := s.ReliabilityLoad(ctx, time.Time{})
		wantAt, perr := time.Parse(tsLayout, drillT0)
		if perr != nil {
			t.Fatalf("parse bucket ts: %v", perr)
		}
		if err != nil || len(buckets) != 1 ||
			buckets[0].Node != "n_1" || !buckets[0].Start.Equal(wantAt) ||
			buckets[0].AdvertisedMs != 60000 || buckets[0].OfferedMs != 30000 ||
			buckets[0].Completed != 3 || buckets[0].Interrupted != 1 ||
			buckets[0].Transitions != 2 {
			t.Fatalf("ReliabilityLoad = %+v, %v; want the bucket through",
				buckets, err)
		}
	}

	// The version-era tables and the credential rows: every row the
	// seed planted reads back, and the box's open-time sweep did not
	// touch a credential the box does not name.
	scalar := func(query string, dest ...any) {
		t.Helper()
		if err := s.db.QueryRow(query).Scan(dest...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	if v >= 5 {
		var files string
		scalar(`SELECT files FROM model_proposals WHERE model = 'drill-model'`,
			&files)
		if files != "[]" {
			t.Fatalf("proposal files = %q; want the seeded draft", files)
		}
		// The declared facts through the store's own surface: the v21
		// seed carries them, and every earlier row migrated up reads
		// as zero — the honest unstated value the column's default
		// leaves on an old draft.
		p, err := s.PendingProposal(ctx, "alice", "drill-model")
		if err != nil || p == nil {
			t.Fatalf("PendingProposal(drill-model) = %v, %v; want the draft",
				p, err)
		}
		wantParams, wantVRAM := 0, 0
		if v >= 21 {
			wantParams, wantVRAM = 14000000000, 49152
		}
		if p.Params != wantParams || p.VRAMTotalMB != wantVRAM {
			t.Fatalf("drill-model facts = %d params, %d MB; want %d and %d",
				p.Params, p.VRAMTotalMB, wantParams, wantVRAM)
		}
	}
	if v >= 8 {
		var seen, episodes int
		scalar(`SELECT COUNT(*) FROM absence_seen`, &seen)
		scalar(`SELECT COUNT(*) FROM absence_episodes`, &episodes)
		if seen != 2 || episodes != 1 {
			t.Fatalf("absence rows = %d seen, %d episodes; want 2 and 1",
				seen, episodes)
		}
		var day string
		scalar(`SELECT day FROM absence_owner_mail WHERE member = 'alice'`,
			&day)
		if day != "2024-01-01" {
			t.Fatalf("owner day = %q; want the seeded cap", day)
		}
	}
	if v >= 10 {
		var member, label, token, bind string
		scalar(`SELECT member FROM member_tokens
			WHERE token_hash = 'drill-tok-hash'`, &member)
		scalar(`SELECT member, label FROM api_keys
			WHERE token_hash = 'drill-key-hash'`, &member, &label)
		scalar(`SELECT token, member FROM node_tokens WHERE node_id = 'n_1'`,
			&token, &bind)
		if member != "alice" || label != "drill-label" ||
			token != "drill-node-token" || bind != "alice" {
			t.Fatalf("credential rows = %q/%q/%q/%q; want alice's three",
				member, label, token, bind)
		}
	}
	if v >= 11 {
		var seeded string
		scalar(`SELECT seeded FROM credstore_seeds WHERE store = 'member-tokens'`,
			&seeded)
		if seeded != drillT0 {
			t.Fatalf("seed marker = %q; want the marker standing", seeded)
		}
	}
	if v >= 15 {
		var day, ts, interval string
		var sliceBP, keepBack int64
		var members, groats int64
		scalar(`SELECT day, ts, interval, slice_bp, keep_back, members, groats
			FROM sweep_log WHERE day = '2024-01-01'`,
			&day, &ts, &interval, &sliceBP, &keepBack, &members, &groats)
		if ts != drillT0 || interval != "24h" || sliceBP != 100 ||
			keepBack != 200 || members != 2 || groats != 30 {
			t.Fatalf("sweep_log row = %q %q %q %d %d %d %d; want the seeded row",
				day, ts, interval, sliceBP, keepBack, members, groats)
		}
		var optOut string
		scalar(`SELECT member FROM sweep_opt_out WHERE member = 'bob'`,
			&optOut)
		if optOut != "bob" {
			t.Fatalf("opt-out = %q; want bob's row standing", optOut)
		}
	}

	// The disciplines survive the migrations: the append-only
	// triggers still refuse, the attestation still refuses, and the
	// per-job index still refuses a double post.
	refused := func(query, want string) {
		t.Helper()
		_, err := s.db.Exec(query)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q = %v; want the refusal %q", query, err, want)
		}
	}
	refused("UPDATE journal SET groats = 0", "append-only")
	refused("DELETE FROM journal", "append-only")
	refused("UPDATE metered_jobs SET prompt = 0", "written once")
	if v >= 4 {
		refused("UPDATE invitations SET invitee = 'x' WHERE id = 1",
			"attestation is immutable")
		refused("DELETE FROM invitations", "append-only records")
	}
	if _, err := s.Append(ctx, Entry{
		Debit: "alice", Credit: "bob", Groats: 1, Kind: "spend",
		Job: "drill-j1",
	}); err == nil || !isUniqueViolation(err) {
		t.Fatalf("duplicate-job append = %v; want the index's refusal", err)
	}
	// The partial unique indexes survive too: a second live code is
	// refused by v4's invitations_code, and a second open draft by
	// v5's model_proposals_open.
	if v >= 4 {
		_, err := s.db.Exec(`INSERT INTO invitations
			(invitee, email, reason, sponsor, drafted_at, code)
			VALUES ('zed', 'zed@example.com', 'the drill', 'alice', ?,
			'DRILL-CODE')`, drillT0)
		if err == nil || !isUniqueViolation(err) {
			t.Fatalf("second DRILL-CODE invitation = %v; want the code "+
				"index's refusal", err)
		}
	}
	if v >= 5 {
		_, err := s.db.Exec(`INSERT INTO model_proposals
			(member, node, model, container, quant, context, engine, files,
			 proposed_at)
			VALUES ('alice', 'n_1', 'drill-model', 'drill-container', 'q4',
			 4096, 'drill-engine', '[]', ?)`, drillT0)
		if err == nil || !isUniqueViolation(err) {
			t.Fatalf("second open proposal = %v; want the open-draft "+
				"index's refusal", err)
		}
	}
}

// TestV1DuplicateJobsRefuseUpgrade pins the v2 index's documented
// failure mode: a v1-era ledger holding two entries for one job —
// legal before #34's index — fails the upgrade loudly. The data is
// wrong, and the operator repairs it, not the store.
func TestV1DuplicateJobsRefuseUpgrade(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v1-dup.db")
	dsn := "file:" + path +
		"?_pragma=foreign_keys(1)&_pragma=recursive_triggers(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open v1 seed: %v", err)
	}
	if _, err := db.Exec(schemaV1SQL); err != nil {
		t.Fatalf("apply v1: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := db.Exec(
		"INSERT INTO schema_migrations (version, applied_at) VALUES (1, ?)",
		drillT0,
	); err != nil {
		t.Fatalf("record v1: %v", err)
	}
	if _, err := db.Exec(
		"INSERT INTO members (name, created) VALUES ('alice', ?)", drillT0,
	); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	for i, job := range []string{"dup-j", "dup-j"} {
		if _, err := db.Exec(
			`INSERT INTO journal (ts, debit, credit, groats, kind, job)
			 VALUES (?, 'alice', 'alice', ?, 'spend', ?)`,
			drillT0, i+1, job,
		); err != nil {
			t.Fatalf("seed duplicate entry: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v1 seed: %v", err)
	}

	if _, err := Open(ctx, path); err == nil {
		t.Fatal("Open accepted a v1 ledger with duplicate jobs; want the " +
			"v2 index to refuse the upgrade")
	} else if !strings.Contains(err.Error(), "migration v2") {
		t.Errorf("Open error = %v; want it to name migration v2", err)
	}
}
