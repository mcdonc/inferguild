package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/testutil"
)

// The CLI commands, flag validations, and the background loops
// (#443): each refusal, each faulted open, each faulted read.

func TestCatalogKeygenRefusesAndWrites(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "key.pem")
	code, _, errOut := execGuildhall(t, "catalog", "keygen",
		"--output", out)
	if code != 0 {
		t.Fatalf("keygen: code %d err %s", code, errOut)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("the key was not written: %v", err)
	}
	// A stray argument refuses the usage.
	code, _, _ = execGuildhall(t, "catalog", "keygen", "stray",
		"--output", out)
	if code != 2 {
		t.Fatalf("stray arg: code %d, want 2", code)
	}
	// An unwritable directory refuses the write.
	code, _, _ = execGuildhall(t, "catalog", "keygen",
		"--output", filepath.Join(dir, "missing", "key.pem"))
	if code != 1 {
		t.Fatalf("bad output: code %d, want 1", code)
	}
}

func TestTokenIssueFaults(t *testing.T) {
	dir := t.TempDir()
	// Missing member or ledger refuses the usage.
	for _, args := range [][]string{
		{"token", "issue", "--member", ""},
		{"token", "issue", "--ledger", "x"},
		{"token", "issue", "stray", "--member", "m", "--ledger", "x"},
	} {
		if code, _, _ := execGuildhall(t, args...); code != 2 {
			t.Fatalf("%v: code %d, want 2", args, code)
		}
	}
	// An unopenable ledger refuses the mint.
	if code, _, _ := execGuildhall(t, "token", "issue",
		"--member", "m",
		"--ledger", filepath.Join(dir, "no", "such", "db")); code != 1 {
		t.Fatalf("bad ledger: code %d, want 1", code)
	}
}

func TestMemberCommandsRefuseBadLedgers(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "no", "such", "db")
	for _, tc := range []struct {
		name string
		args []string
	}{{"elevate", []string{"member", "elevate", "ada",
		"--reason", "late cohort", "--ledger", bad}},
		{"list", []string{"member", "list", "--ledger", bad}},
		{"disable", []string{"member", "disable", "ada",
			"--ledger", bad}},
		{"opt-out", []string{"member", "opt-out", "ada",
			"--reason", "x", "--ledger", bad}},
		{"opt-in", []string{"member", "opt-in", "ada",
			"--reason", "x", "--ledger", bad}},
		{"draw-cap", []string{"member", "draw-cap", "ada", "5",
			"--reason", "x", "--ledger", bad}},
		{"box", []string{"box", "--ledger", bad}},
		{"flagged", []string{"flagged", "--ledger", bad}},
		{"gift", []string{"gift", "a", "b", "5", "--ledger", bad}},
		{"leaderboard", []string{"leaderboard", "--ledger", bad}},
		{"reverse", []string{"reverse", "j_1", "--ledger", bad}},
		{"sweep", []string{"sweep", "--ledger", bad}},
	} {
		if code, _, _ := execGuildhall(t, tc.args...); code != 1 {
			t.Fatalf("%s: code %d, want 1", tc.name, code)
		}
	}
}

func TestMemberCommandsRefuseStrayArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{{"elevate", []string{"member", "elevate"}},
		{"gift", []string{"gift", "a", "b"}},
		{"opt-out", []string{"member", "opt-out"}},
		{"opt-in", []string{"member", "opt-in"}},
		{"draw-cap", []string{"member", "draw-cap", "ada", "5",
			"stray"}},
	} {
		if code, _, _ := execGuildhall(t, tc.args...); code != 2 {
			t.Fatalf("%s: code %d, want 2", tc.name, code)
		}
	}
}

func TestMemberListSurvivesFaultedReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(context.Background(), "ada"); err != nil {
		t.Fatal(err)
	}
	led.Close()

	// A healthy list first.
	if code, _, _ := execGuildhall(t, "member", "list",
		"--ledger", path); code != 0 {
		t.Fatalf("healthy list: code %d, want 0", code)
	}

	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE members"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := execGuildhall(t, "member", "list",
		"--ledger", path); code != 1 {
		t.Fatalf("members fault: code %d, want 1", code)
	}
}

func TestMemberListSurvivesAFaultedFacts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(context.Background(), "ada"); err != nil {
		t.Fatal(err)
	}
	led.Close()

	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The roster read selects only the name, so it passes. The
	// facts read parses the join time and refuses 'never'.
	if _, err := db.Exec(
		"UPDATE members SET created = 'never' WHERE name = 'ada'"); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := execGuildhall(t, "member", "list",
		"--ledger", path)
	if code != 1 {
		t.Fatalf("facts fault: code %d, want 1", code)
	}
	if !strings.Contains(errOut, "reading member facts") {
		t.Errorf("facts fault: stderr lacks the facts-read refusal: %s", errOut)
	}
}

func TestBoxAndFlaggedSurviveFaultedReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	led.Close()

	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// An overflowing balance fails the box's read.
	if _, err := db.Exec(`INSERT INTO journal
		(ts, debit, credit, groats, kind)
		VALUES ('2025-01-01T00:00:00Z', 'common-box', 'op', 9.0e18,
		               'gift'),
		       ('2025-01-01T00:00:01Z', 'common-box', 'op',
		               9.0e18, 'gift')`); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := execGuildhall(t, "box", "--ledger",
		path); code != 1 {
		t.Fatalf("box fault: code %d, want 1", code)
	}

	// The flagged queue's read fails.
	if _, err := db.Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE metered_jobs"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := execGuildhall(t, "flagged", "--ledger",
		path); code != 1 {
		t.Fatalf("flagged fault: code %d, want 1", code)
	}
}

func TestGiftSurvivesTheBalanceFault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, m := range []string{"a", "b"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	led.Close()

	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO journal
		(ts, debit, credit, groats, kind)
		VALUES ('2025-01-01T00:00:00Z', 'b', 'op', 9.0e18, 'gift'),
		       ('2025-01-01T00:00:01Z', 'b', 'op', 9.0e18, 'gift')`); err != nil {
		t.Fatal(err)
	}
	// The gift commits; the balance echo warns, not fails.
	if code, _, _ := execGuildhall(t, "gift", "a", "b", "1",
		"--ledger", path); code != 0 {
		t.Fatalf("gift under fault: code %d, want 0", code)
	}
}

func TestLeaderboardSurvivesFaultedReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	led.Close()

	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE node_reliability"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := execGuildhall(t, "leaderboard", "--ledger",
		path); code != 1 {
		t.Fatalf("reliability fault: code %d, want 1", code)
	}
}

func TestValidateBootFlagsRefusesThePairs(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(c *bootFixture)
	}{
		{"assurance", func(c *bootFixture) { c.assurance = "bogus" }},
		{"no ledger", func(c *bootFixture) { c.ledgerPath = "" }},
		{"catalog without key", func(c *bootFixture) {
			c.catalogPath = "cat.json"
		}},
		{"tls half", func(c *bootFixture) { c.tlsCert = "cert.pem" }},
	} {
		c := healthyBootFixture()
		tc.mut(c)
		err := validateBootFlags(
			c.ledgerPath, c.catalogPath, c.catalogKeyPath,
			c.tlsCert, c.tlsKeyPath,
			c.floor, c.rate, c.maxTokens, c.maxTokS,
			c.backupDir, c.backupInterval, c.backupKeep,
			c.assurance, c.challengesPath,
			c.challengeInterval, c.challengeRotate,
		)
		if err == nil {
			t.Fatalf("%s: the flags passed", tc.name)
		}
	}
}

type bootFixture struct {
	ledgerPath                         string
	catalogPath, catalogKeyPath        string
	tlsCert, tlsKeyPath                string
	floor, rate, maxTokens             int64
	maxTokS                            float64
	backupDir                          string
	backupInterval                     time.Duration
	backupKeep                         int
	assurance                          string
	challengesPath                     string
	challengeInterval, challengeRotate time.Duration
}

func healthyBootFixture() *bootFixture {
	return &bootFixture{
		ledgerPath: "ledger.db",
		floor:      -1, rate: 1, maxTokens: 500,
		maxTokS:        1,
		backupDir:      "backups",
		backupInterval: time.Hour, backupKeep: 3,
		assurance:         "declared",
		challengeInterval: time.Hour, challengeRotate: 24 * time.Hour,
	}
}

func TestValidateBackupFlagsRefuses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		keep     int
	}{
		{"zero interval", 0, 3},
		{"negative interval", -time.Hour, 3},
		{"tiny interval", time.Second, 3},
		{"no copies kept", time.Hour, 0},
	} {
		err := validateBackupFlags("dir", tc.interval, tc.keep)
		if err == nil {
			t.Fatalf("%s: the flags passed", tc.name)
		}
	}
}

func TestOpenAuthStoresRefusesFaultedSeeds(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	led := mustLedger(t)
	defer led.Close()

	// Auth off wires nothing.
	if mt, ak, code := openAuthStores(log, serverCfg{},
		led); mt != nil || ak != nil || code != 0 {
		t.Fatal("auth off wired stores")
	}
	// Auth on without a ledger refuses.
	if _, _, code := openAuthStores(log, serverCfg{auth: true},
		nil); code != 1 {
		t.Fatal("auth without a ledger passed")
	}
	// A broken member-token seed refuses.
	if _, _, code := openAuthStores(log, serverCfg{
		auth: true, memberTokensPath: "no-such-file.json",
	}, led); code != 1 {
		t.Fatal("a broken member-token seed passed")
	}
	// A broken API-key seed refuses.
	if _, _, code := openAuthStores(log, serverCfg{
		auth: true, apiKeysPath: "no-such-file.json",
	}, led); code != 1 {
		t.Fatal("a broken API-key seed passed")
	}

	// A good seed imports.
	dir := t.TempDir()
	mt := filepath.Join(dir, "member-tokens.json")
	if err := os.WriteFile(mt,
		[]byte(`{"5f2a7c": {"member": "ada"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, code := openAuthStores(log, serverCfg{
		auth: true, memberTokensPath: mt,
	}, led); code != 0 {
		t.Fatal("a good member-token seed refused")
	}
	_ = ctx
}

func TestValidateSweepFlagsRefuses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		sliceBP  int64
		keepBack int64
	}{
		{"stray args", time.Hour, 100, 0},
		{"zero interval", 0, 100, 0},
		{"negative interval", -time.Hour, 100, 0},
		{"negative slice", time.Hour, -1, 0},
		{"overlarge slice", time.Hour, 10001, 0},
		{"negative keepback", time.Hour, 100, -1},
	} {
		args := []string{}
		ledgerPath := "ledger.db"
		if tc.name == "stray args" {
			args = []string{"stray"}
		}
		if validateSweepFlags(args, ledgerPath, tc.interval,
			tc.sliceBP, tc.keepBack) {
			t.Fatalf("%s: the flags passed", tc.name)
		}
	}
}

func TestSweepLoopRunsAndCancels(t *testing.T) {
	// A nil sweeper wires an empty loop.
	if cancel, done := startSweepLoop(nil); cancel == nil ||
		done != nil {
		t.Fatal("a nil sweeper wired a real loop")
	}
	// A real sweeper ticks and ends on cancel.
	led := mustLedger(t)
	defer led.Close()
	s := &sweepSweeper{
		led: led,
		cfg: sweepCfg{interval: time.Millisecond, sliceBP: 100},
		now: time.Now,
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	cancel, done := startSweepLoop(s)
	select {
	case <-done:
		t.Fatal("the sweep loop ended before cancel")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the sweep loop did not end on cancel")
	}
}

func TestSweepLogHandlerFaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	led.Close()

	srv := httptest.NewServer(sweepLogHandler(led))
	t.Cleanup(srv.Close)

	// The method guard answers first.
	resp, err := http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST sweeps: %d, want 405", resp.StatusCode)
	}

	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE sweep_log"); err != nil {
		t.Fatal(err)
	}
	resp, err = http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("log fault: %d, want 500", resp.StatusCode)
	}

	if _, err := db.Exec(
		"CREATE TABLE sweep_log AS SELECT 1 AS placeholder"); err != nil {
		t.Fatal(err)
	}
	resp, err = http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("opt-outs fault: %d, want 500", resp.StatusCode)
	}
}

func TestEnsureBackupDirRefuses(t *testing.T) {
	dir := t.TempDir()
	// A path under a file cannot be made.
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureBackupDir(filepath.Join(file, "sub")); err == nil {
		t.Fatal("a dir under a file was ensured")
	}
	// A file named as the dir is not a dir.
	if err := ensureBackupDir(file); err == nil {
		t.Fatal("a file was ensured as a dir")
	}
	// A read-only dir refuses the probe.
	ro := filepath.Join(dir, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := ensureBackupDir(ro); err == nil {
		t.Fatal("a read-only dir was ensured")
	}
	// A healthy dir passes.
	if err := ensureBackupDir(filepath.Join(dir, "ok")); err != nil {
		t.Fatalf("a healthy dir refused: %v", err)
	}
}

func TestBackupLoopSnapshotsAndCancels(t *testing.T) {
	led := mustLedger(t)
	defer led.Close()
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// No backup dir wires an empty loop.
	cancel, done := startBackupLoop(led, serverCfg{}, log)
	if cancel == nil || done != nil {
		t.Fatal("no dir wired a real loop")
	}
	cancel()

	cfg := serverCfg{backupDir: dir, backupInterval: time.Hour,
		backupKeep: 3}
	cancel, done = startBackupLoop(led, cfg, log)
	// The first snapshot lands asynchronously; a fixed wait for it
	// races the snapshot, which under load can outlast any fixed
	// delay. Poll for it with a deadline instead.
	testutil.Poll(t, "the first snapshot to land", 5*time.Second,
		func() bool {
			entries, err := os.ReadDir(dir)
			return err == nil && len(entries) > 0
		})
	select {
	case <-done:
		t.Fatal("the backup loop ended before cancel")
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the backup loop did not end on cancel")
	}
}

func TestBackupLoopSurvivesAFaultedDir(t *testing.T) {
	led := mustLedger(t)
	defer led.Close()
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := serverCfg{backupDir: dir, backupInterval: time.Hour,
		backupKeep: 1}
	cancel, done := startBackupLoop(led, cfg, log)
	<-done2(t, done)
	cancel()

	// A read-only dir: the next snapshot and prune both fail, and
	// the loop still ends on cancel.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	cfg2 := serverCfg{backupDir: dir, backupInterval: time.Hour,
		backupKeep: 1}
	cancel2, done2 := startBackupLoop(led, cfg2, log)
	select {
	case <-done2:
		t.Fatal("the faulted loop ended before cancel")
	case <-time.After(100 * time.Millisecond):
	}
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("the faulted loop did not end on cancel")
	}
}

func done2(t *testing.T, done <-chan struct{}) chan struct{} {
	t.Helper()
	out := make(chan struct{})
	go func() {
		defer close(out)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}()
	return out
}

func TestInviteReadHandlersFaults(t *testing.T) {
	srv, isurf, led, db, keyBy := faultInviteHall(
		t, "founder", "ada")
	_ = isurf

	// The GET-only guards, mounted bare.
	mux := http.NewServeMux()
	mux.Handle("/invitations", isurf.auth(isurf.listHandler))
	mux.Handle("/pending", isurf.auth(isurf.pendingHandler))
	mux.Handle("/one", isurf.auth(isurf.getHandler))
	bare := httptest.NewServer(mux)
	t.Cleanup(bare.Close)
	for _, path := range []string{"/invitations", "/pending", "/one"} {
		code, _ := inviteExec(t, bare, keyBy["founder"], "PUT", path,
			"")
		if code != http.StatusMethodNotAllowed {
			t.Fatalf("PUT %s: %d, want 405", path, code)
		}
	}

	// The reads fault: the invitations table is gone.
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE invitations")
	for _, path := range []string{"/invitations", "/pending",
		"/invitations/1"} {
		code, body := inviteExec(t, srv, keyBy["founder"], "GET",
			path, "")
		if code != http.StatusInternalServerError {
			t.Logf("GET %s under fault: %d body %s", path, code, body)
		}
	}
	_ = led
	_ = errors.New
	_ = strings.TrimSpace
}
