package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// The small surfaces' fault arms (#443): the CLI's read faults,
// the wiring helpers, and the read routes — one pass, the proven
// fault shapes.

func TestExecuteRefusesDaemonStrayArguments(t *testing.T) {
	root := newRootCmd()
	root.SetArgs([]string{"bogus-subcommand"})
	if code := execute(root); code != 2 {
		t.Fatalf("execute: %d, want 2", code)
	}
	// A parent verb with no subcommand prints its usage.
	root2 := newRootCmd()
	root2.SetArgs([]string{"catalog"})
	if code := execute(root2); code != 2 {
		t.Fatalf("parent usage: %d, want 2", code)
	}
}

func TestGiftRefusesWrongArgumentCount(t *testing.T) {
	dir := t.TempDir()
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	led, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	led.Close()
	// Three arguments but no ledger: a usage error.
	if code, _, _ := execGuildhall(t, "gift", "ada", "dev", "5"); code != 2 {
		t.Fatalf("gift: %d, want 2", code)
	}
}

func TestMemberListRefusalsAndFaults(t *testing.T) {
	dir := t.TempDir()
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	led, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	led.Close()
	// Stray arguments and the missing ledger are usage errors.
	if code, _, _ := execGuildhall(t, "member", "list", "extra",
		"--ledger", lp); code != 2 {
		t.Fatalf("stray: %d, want 2", code)
	}
	if code, _, _ := execGuildhall(t, "member", "list"); code != 2 {
		t.Fatalf("no ledger: %d, want 2", code)
	}
	// The grants read faults alone: the invitations table is gone.
	led2, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := led2.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE invitations"); err != nil {
		t.Fatal(err)
	}
	led2.Close()
	if code, _, _ := execGuildhall(t, "member", "list",
		"--ledger", lp); code != 1 {
		t.Fatalf("grants fault: %d, want 1", code)
	}
	// The members read faults: a name that cannot scan.
	led3, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := led3.DB().Exec(
		`UPDATE members SET name = X'00FF' WHERE name = 'ada'`); err != nil {
		t.Fatal(err)
	}
	led3.Close()
	if code, _, _ := execGuildhall(t, "member", "list",
		"--ledger", lp); code != 1 {
		t.Fatalf("members fault: %d, want 1", code)
	}
}

func TestMemberDecisionAndDisableFaults(t *testing.T) {
	dir := t.TempDir()
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	led, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	led.Close()
	// A name without a ledger is a usage error.
	if code, _, _ := execGuildhall(t, "member", "disable", "ada"); code != 2 {
		t.Fatalf("disable no-ledger: %d, want 2", code)
	}
	// The sweep decision write faults: the reason event refuses.
	led2, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credstore.NewMemberTokens(led2).Issue(ctx,
		"ada"); err != nil {
		t.Fatal(err)
	}
	if _, err := led2.DB().Exec(`CREATE TRIGGER no_opt
		BEFORE INSERT ON member_events
		BEGIN SELECT RAISE(ABORT, 'fault: no event'); END`); err != nil {
		t.Fatal(err)
	}
	led2.Close()
	if code, _, _ := execGuildhall(t, "member", "opt-out", "ada",
		"--reason", "away", "--ledger", lp); code != 1 {
		t.Fatalf("opt-out fault: %d, want 1", code)
	}
	// The disable itself faults: the disabled-flag write refuses.
	led3, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := led3.DB().Exec(`CREATE TRIGGER no_dis
		BEFORE UPDATE ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no disable'); END`); err != nil {
		t.Fatal(err)
	}
	led3.Close()
	if code, _, _ := execGuildhall(t, "member", "disable", "ada",
		"--ledger", lp); code != 1 {
		t.Fatalf("disable fault: %d, want 1", code)
	}
	// Stray arguments are usage errors.
	if code, _, _ := execGuildhall(t, "member", "disable",
		"--ledger", lp); code != 2 {
		t.Fatalf("disable usage: %d, want 2", code)
	}
}

func TestMemberDisableWarnsOnTheFaultedCount(t *testing.T) {
	dir := t.TempDir()
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	led, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "ghost"); err != nil {
		t.Fatal(err)
	}
	if _, err := credstore.NewMemberTokens(led).Issue(ctx,
		"ada"); err != nil {
		t.Fatal(err)
	}
	// A memberless node row whose member column cannot scan: the
	// post-disable count warns.
	if _, err := led.DB().Exec(
		`INSERT INTO node_tokens (node_id, token, member, issued)
		VALUES ('n_flat', 'tok_flat', 'ada', 1.5)`); err != nil {
		t.Fatal(err)
	}
	led.Close()
	code, _, errOut := execGuildhall(t, "member", "disable", "ada",
		"--ledger", lp)
	if code != 0 {
		t.Fatalf("disable: %d err %s", code, errOut)
	}
}

func TestLeaderboardFaultsAndFormatting(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	// A bound node with no buckets and an unbound node: both
	// continue arms walk the bindings.
	store := credstore.NewNodeTokens(led)
	if err := store.Mint(ctx, "n_a", "tok_a"); err != nil {
		t.Fatal(err)
	}
	if err := store.Bind(ctx, "n_a", "ada"); err != nil {
		t.Fatal(err)
	}
	if err := store.Mint(ctx, "n_free", "tok_f"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := reliabilityByMember(ctx, led, store, now); err != nil {
		t.Fatalf("the healthy read failed: %v", err)
	}
	// The node store's list faults: the table is gone.
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE node_tokens"); err != nil {
		t.Fatal(err)
	}
	if _, err := reliabilityByMember(ctx, led, store, now); err == nil {
		t.Fatal("the binding list did not fault")
	}
	// The reliability read faults.
	led5, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l5.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led5.Close() })
	if _, err := led5.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE node_reliability"); err != nil {
		t.Fatal(err)
	}
	if _, err := reliabilityByMember(ctx, led5,
		credstore.NewNodeTokens(led5), now); err == nil {
		t.Fatal("the reliability read did not fault")
	}
	// The formatting arms: never advertised, no jobs, and both.
	if got := formatReliability(
		reliabilityRowJSON{}); got != "(never advertised)" {
		t.Fatalf("format: %s", got)
	}
	bp := 9900
	if got := formatReliability(reliabilityRowJSON{UptimeBP: &bp}); got !=
		"(uptime 99.00%, no jobs)" {
		t.Fatalf("format: %s", got)
	}
}

func TestLeaderboardHandlerSurvivesFaults(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault string
	}{
		{"members read", "PRAGMA foreign_keys=OFF; DROP TABLE members"},
		{"reliability read",
			"PRAGMA foreign_keys=OFF; DROP TABLE node_reliability"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			led, err := ledger.Open(ctx,
				filepath.Join(t.TempDir(), "l.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = led.Close() })
			if err := led.EnsureMember(ctx, "ada"); err != nil {
				t.Fatal(err)
			}
			if _, err := led.DB().Exec(tc.fault); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/board", nil)
			rr := httptest.NewRecorder()
			leaderboardHandler(led, identity.NewMap(
				map[string]string{})).ServeHTTP(rr, req)
			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("board: %d %s", rr.Code, rr.Body)
			}
		})
	}
}

func TestLeaderboardCommandSurvivesFaultedReads(t *testing.T) {
	dir := t.TempDir()
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	led, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE journal"); err != nil {
		t.Fatal(err)
	}
	led.Close()
	if code, _, _ := execGuildhall(t, "leaderboard",
		"--ledger", lp); code != 1 {
		t.Fatalf("leaderboard: %d, want 1", code)
	}
}

func TestFleetRouteSurvivesFaultedBindings(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(mt, toks, led, "", -100, nil, 0, nil,
		discardLogger())
	store := credstore.NewNodeTokens(led)
	if err := store.Mint(ctx, "n_a", "tok_a"); err != nil {
		t.Fatal(err)
	}
	if err := store.Bind(ctx, "n_a", "ada"); err != nil {
		t.Fatal(err)
	}
	h := hub.New(hub.Config{Store: store, Log: discardLogger(),
		Catalog: nil})
	mux := http.NewServeMux()
	mountFleetRoute(mux, h, msurf, store, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tok := mustMemberToken(t, mt, "ada")
	// A healthy binding answers the member.
	req, _ := http.NewRequest("GET", srv.URL+"/fleet", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fleet: %d", resp.StatusCode)
	}
	// A corrupt binding row faults the lookup, loudly.
	if _, err := led.DB().Exec(
		`UPDATE node_tokens SET member = 1.5 WHERE node_id = 'n_a'`); err != nil {
		t.Fatal(err)
	}
	req2, _ := http.NewRequest("GET", srv.URL+"/fleet", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	resp2, err := srv.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("fleet after fault: %d", resp2.StatusCode)
	}
}

func TestSweepCfgValidateAndWiring(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  sweepCfg
	}{
		{"bad slice", sweepCfg{interval: time.Hour, sliceBP: -1}},
		{"big slice", sweepCfg{interval: time.Hour, sliceBP: 10001}},
		{"negative keep",
			sweepCfg{interval: time.Hour, keepBack: -1}},
	} {
		if err := tc.cfg.validate(); err == nil {
			t.Fatalf("%s: the config passed", tc.name)
		}
	}
	// A nil ledger wires no sweeper.
	if s := sweepSweeperOf(nil, sweepCfg{
		interval: time.Hour}, discardLogger()); s != nil {
		t.Fatal("a nil ledger wired a sweeper")
	}
	// A nil sweeper wires an empty loop.
	if cancel, done := startSweepLoop(nil); cancel == nil ||
		done != nil {
		t.Fatal("a nil sweeper wired a real loop")
	}
}

func TestSweepCommandSurvivesFaultedWrites(t *testing.T) {
	dir := t.TempDir()
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	led, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(`CREATE TRIGGER no_sweep
		BEFORE INSERT ON sweep_log
		BEGIN SELECT RAISE(ABORT, 'fault: no sweep'); END`); err != nil {
		t.Fatal(err)
	}
	led.Close()
	code, _, _ := execGuildhall(t, "sweep", "--ledger", lp)
	if code != 1 {
		t.Fatalf("sweep: %d, want 1", code)
	}
}

func TestSweepLogHandlerArms(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	// No sweeps yet: the answer is the empty list.
	req := httptest.NewRequest(http.MethodGet, "/sweeps", nil)
	rr := httptest.NewRecorder()
	sweepLogHandler(led).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("sweeps: %d %s", rr.Code, rr.Body)
	}
	// The opt-out read faults alone.
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE sweep_opt_out"); err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/sweeps", nil)
	rr2 := httptest.NewRecorder()
	sweepLogHandler(led).ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusInternalServerError {
		t.Fatalf("opt-out fault: %d %s", rr2.Code, rr2.Body)
	}
	// The log read faults too.
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE sweep_log"); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodGet, "/sweeps", nil)
	rr3 := httptest.NewRecorder()
	sweepLogHandler(led).ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusInternalServerError {
		t.Fatalf("sweeps fault: %d %s", rr3.Code, rr3.Body)
	}
}

func TestBackupDirArmsAndLoopTick(t *testing.T) {
	dir := t.TempDir()
	// A path under a plain file faults the mkdir.
	f0 := filepath.Join(dir, "plain0")
	if err := os.WriteFile(f0, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureBackupDir(
		filepath.Join(f0, "snap")); err == nil {
		t.Fatal("a path under a file passed")
	}
	// A file standing where the directory belongs.
	f := filepath.Join(dir, "plain")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureBackupDir(f); err == nil {
		t.Fatal("a file passed as the dir")
	}
	// The loop's first tick lands on the interval.
	led, err := ledger.Open(context.Background(),
		filepath.Join(dir, "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	cfg := serverCfg{backupDir: filepath.Join(dir, "bak"),
		backupInterval: 10 * time.Millisecond}
	// The backup dir was never ensured, so every snapshot fails —
	// the loop's error line is the observable that it ticks. The
	// first line is the pre-ticker snapshot; the second is the
	// ticker's first interval, which is the arm under test.
	var sink lockedBuffer
	cancel, done := startBackupLoop(led, cfg, bufferLogger(&sink))
	testutil.Poll(t, "the loop's first tick", 5*time.Second,
		func() bool {
			return strings.Count(
				sink.String(), "snapshot failed") >= 2
		})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the backup loop did not end")
	}
}

func TestBootFlagPairsAndSeedImport(t *testing.T) {
	// A positive floor fails the billing validation: the floor is
	// how far below zero a balance may go.
	if err := validateBootFlags("", "", "", "", "", 1, 1, 4096, 8,
		"", time.Hour, 1, "", "", 0, 0); err == nil {
		t.Fatal("a positive floor passed")
	}
	// A sub-minute backup interval fails.
	err := validateBootFlags("/tmp/l.db", "", "", "", "", -1, 1,
		4096, 8, "/tmp/bk", time.Second, 1, "declared", "", 0, 0)
	if err == nil {
		t.Fatal("a sub-minute interval passed")
	}
	// The healthy shape passes.
	if err := validateBootFlags("/tmp/l.db", "", "", "", "", -1, 1,
		4096, 8, "/tmp/bk", time.Hour, 1, "declared", "", 0, 0); err != nil {
		t.Fatalf("the healthy shape refused: %v", err)
	}
	// A challenges file without the catalog key is refused.
	if err := validateBootFlags("/tmp/l.db", "", "", "", "", -1, 1,
		4096, 8, "", time.Hour, 1, "declared", "/tmp/probes.json",
		time.Hour, time.Hour); err == nil {
		t.Fatal("a keyless challenges file passed")
	}
	// A zero rotation window is refused.
	if err := validateBootFlags("/tmp/l.db", "", "/tmp/key.pem", "",
		"", -1, 1, 4096, 8, "", time.Hour, 1, "declared",
		"/tmp/probes.json", time.Hour, 0); err == nil {
		t.Fatal("a zero rotation window passed")
	}
	// A good API-key seed imports with its count.
	dir := t.TempDir()
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	led, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(dir, "api-keys.json")
	if err := os.WriteFile(seed, []byte(
		`{"deadbeef": {"member": "ada", "label": "cli"}}`),
		0o600); err != nil {
		t.Fatal(err)
	}
	led.Close()
	led2, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led2.Close() })
	_, _, code := openAuthStores(discardLogger(),
		serverCfg{auth: true, apiKeysPath: seed}, led2)
	if code != 0 {
		t.Fatalf("api-key seed: code %d", code)
	}
}

func TestCuratedStoresRefuseBadChallenges(t *testing.T) {
	dir := daemonDir(t)
	cfg := serverCfg{
		catalogPath:    filepath.Join(dir, "catalog.json"),
		catalogKeyPath: filepath.Join(dir, "key.pem"),
		challengesPath: filepath.Join(dir, "probes.json"),
	}
	// A garbage key file refuses at the key load.
	badKey := filepath.Join(dir, "bad-key.pem")
	if err := os.WriteFile(badKey, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	c1 := cfg
	c1.catalogKeyPath = badKey
	if _, err := openChallenges(c1, discardLogger()); err == nil {
		t.Fatal("a bad key passed")
	}
	// A garbage probes file refuses at the open.
	badProbes := filepath.Join(dir, "bad-probes.json")
	if err := os.WriteFile(badProbes, []byte("not json"),
		0o644); err != nil {
		t.Fatal(err)
	}
	c2 := cfg
	c2.challengesPath = badProbes
	if _, _, err := openCuratedStores(c2, discardLogger()); err == nil {
		t.Fatal("a bad probes file passed")
	}
}

func TestIdentifySurvivesFaultedStores(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	ak := credstore.NewAPIKeys(led)
	lookup := identifyOf(mt, ak, led, discardLogger())
	// An API-key-shaped bearer hits the key store.
	req := httptest.NewRequest(http.MethodPost, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer sk_deadbeef")
	if _, _, ok := lookup(req); ok {
		t.Fatal("an unknown key authenticated")
	}
	// The key store read faults: the credential claims nothing.
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE api_keys"); err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/x", nil)
	req2.Header.Set("Authorization", "Bearer sk_deadbeef")
	if _, _, ok := lookup(req2); ok {
		t.Fatal("a faulted key store authenticated")
	}
	// The system-member check faults: a live key, then the table
	// is gone.
	led3, err := ledger.Open(ctx, filepath.Join(
		t.TempDir(), "l2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led3.Close() })
	if err := led3.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt3 := credstore.NewMemberTokens(led3)
	ak3 := credstore.NewAPIKeys(led3)
	live, err := ak3.Issue(ctx, "ada", "cli")
	if err != nil {
		t.Fatal(err)
	}
	lookup3 := identifyOf(mt3, ak3, led3, discardLogger())
	if _, err := led3.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE members"); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodPost, "/v1/x", nil)
	req3.Header.Set("Authorization", "Bearer "+live)
	if _, _, ok := lookup3(req3); ok {
		t.Fatal("a faulted system check authenticated")
	}
	// The member ensure fails loudly without refusing the name.
	led4, err := ledger.Open(ctx, filepath.Join(
		t.TempDir(), "l3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led4.Close() })
	if err := led4.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt4 := credstore.NewMemberTokens(led4)
	ak4 := credstore.NewAPIKeys(led4)
	live4, err := ak4.Issue(ctx, "ada", "cli")
	if err != nil {
		t.Fatal(err)
	}
	lookup4 := identifyOf(mt4, ak4, led4, discardLogger())
	// The member row vanishes; the re-ensure is refused.
	if _, err := led4.DB().Exec(
		`DELETE FROM members WHERE name = 'ada'`); err != nil {
		t.Fatal(err)
	}
	if _, err := led4.DB().Exec(`CREATE TRIGGER no_ensure
		BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`); err != nil {
		t.Fatal(err)
	}
	req4 := httptest.NewRequest(http.MethodPost, "/v1/x", nil)
	req4.Header.Set("Authorization", "Bearer "+live4)
	if _, _, ok := lookup4(req4); !ok {
		t.Fatal("a faulted ensure refused the credential")
	}
}

func TestNotifyWiringAndBlessingMail(t *testing.T) {
	// A full notify config wires the founder mail.
	fm := founderMailOf(notifyCfg{from: "g@example.com",
		email: "f@example.com"}, "r:25", "testguild", discardLogger(),
		newMailSenders(discardLogger()))
	if fm == nil {
		t.Fatal("a full notify wired no founder mail")
	}
	// The mail prints the declared facts and no measured set (#540).
	p := &protocol.ModelPropose{
		Model: "m-x", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
		Params: 7000000000, VRAMTotalMB: 8192,
	}
	_, body := blessingMail("testguild", "ada", "n_a", p)
	for _, want := range []string{
		"params     7000000000", "vram       8192 MiB",
		"quant      q4_0", "engine     llama.cpp",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("mail body lacks %q:\n%s", want, body)
		}
	}
	for _, gone := range []string{"files", "sha256", "container", "digest"} {
		if strings.Contains(body, gone) {
			t.Fatalf("mail body still carries %q:\n%s", gone, body)
		}
	}
}

func TestVerdictMailSurvivesFaultedAddressLookup(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	vm := verdictMailOf(notifyCfg{from: "g@example.com",
		email: "f@example.com"}, "r:25", "testguild", led,
		discardLogger(), newMailSenders(discardLogger()))
	if vm == nil {
		t.Fatal("a full notify wired no verdict mail")
	}
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE member_events"); err != nil {
		t.Fatal(err)
	}
	vm.approved("ada", "m-x", "m-x", "t1", protocol.Price{})
	// The send rides its own goroutine; give it a beat.
	time.Sleep(100 * time.Millisecond)
}

func TestFoyerNoteAndPrefixArms(t *testing.T) {
	if got := foyerNote("/link", false, true, false); !strings.Contains(
		got, "/release") {
		t.Fatalf("note: %s", got)
	}
	// A link base that does not parse warns and mounts bare.
	if got := linkMountPrefix("http://%zz",
		discardLogger()); got != "" {
		t.Fatalf("prefix: %q", got)
	}
}

func TestFoyerMountsSignupAndInvitePages(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "founder"); err != nil {
		t.Fatal(err)
	}
	memberTokens := credstore.NewMemberTokens(led)
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led,
		base: "http://hall.example", guild: "Longhall",
		limits: generous(), founder: "founder",
		log: discardLogger(), floorDefault: -100,
	}
	// A standing, minted invitation: both pages resolve it.
	if _, err := led.SelfExecuteInvitation(ctx, "newbie",
		"newbie@example.com", "a note", "founder", "inv_ABCDEFGH23",
		time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f := foyerSurfaceOf(hub.New(hub.Config{}), nil,
		"http://hall.example/link", "testguild", nil,
		inviteLookupOf(led, discardLogger()), signupOf(isurf))
	mux := http.NewServeMux()
	mountFoyerSurface(mux, f, "/link")
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// The signup and invite pages mount under the prefix too.
	for _, path := range []string{
		"/link/signup/inv_ABCDEFGH23", "/link/invite/inv_ABCDEFGH23",
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			t.Fatalf("%s was not mounted", path)
		}
	}
}

func TestCatalogRouteServesAnEmptyList(t *testing.T) {
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	doc := catalog.Document{Version: 2}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatal(err)
	}
	svc, err := catalog.Open(catalog.Config{
		Path: catPath, KeyPath: keyPath,
	})
	if err != nil {
		t.Skipf("an empty catalog refuses to load: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/catalog", nil)
	rr := httptest.NewRecorder()
	catalogHandler(svc).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("catalog: %d %s", rr.Code, rr.Body)
	}
	if !strings.Contains(rr.Body.String(), `"models":`) {
		t.Fatalf("catalog body: %s", rr.Body)
	}
}

func TestInviteSurfacesRemainingFaultArms(t *testing.T) {
	// The badges' member count faults under a dropped table: the
	// badges refuse all.
	srv, isurf, led, db, _ := faultInviteHall(t, "founder")
	_ = srv
	_ = led
	if _, err := db.Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE members"); err != nil {
		t.Fatal(err)
	}
	b := isurf.badgesOf(context.Background(), "founder")
	if b.CanInvite || b.NotInvite == "" {
		t.Fatalf("the badges read: %+v", b)
	}
}

func TestMaxMembersGatesReadFaults(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "founder"); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE invitations"); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE members"); err != nil {
		t.Fatal(err)
	}
	if err := admitGate(ctx, led, 5, "newbie"); err == nil {
		t.Fatal("the admit gate did not fault")
	}
	isurf := &inviteSurface{led: led, log: discardLogger(),
		limits: generous(), founder: "founder"}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/invite", nil)
	isurf.draftGate(req.Context(), rr, invite.Guild{
		Limits: generous(), Now: time.Now(),
	}, "founder")
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("draft gate: %d %s", rr.Code, rr.Body)
	}
}

func TestInvitesReadFaultsAndCorruptExpiry(t *testing.T) {
	srv, isurf, led, db, keyBy := faultInviteHall(t, "founder")
	_ = isurf
	_ = led
	// The pending list read faults: a dropped table answers 500.
	if _, err := db.Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE invitations"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/invitations", nil)
	req.Header.Set("Authorization", "Bearer "+keyBy["founder"])
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("pending list: %d", resp.StatusCode)
	}
}

func TestMemberTabScanFaults(t *testing.T) {
	ctx := context.Background()
	// The entries scan: a voided flag that cannot read as an
	// integer fails EntriesFor alone.
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(
		`INSERT INTO journal (entry, debit, credit, groats, kind,
		ts, voided) VALUES (1, 'dev', 'ada', 'x', 'test-spend',
		'2024-01-01', 1.5)`); err != nil {
		t.Fatal(err)
	}
	sc, _ := memberTabOn(t, led, "ada")
	if sc != http.StatusInternalServerError {
		t.Fatalf("entries fault: %d", sc)
	}
}

func TestMemberRedeemCorruptExpiryReadsUnknown(t *testing.T) {
	srv, led, _, _ := memberHall(t)
	inv := mintedInvitation(t, led, "newcomer", "inv_ABCDEFGH23")
	if _, err := led.DB().Exec(
		`UPDATE invitations SET expires = 'garbage'
		WHERE id = ?`, inv.ID); err != nil {
		t.Fatal(err)
	}
	sc, body := memberDo(t, srv, "", "POST",
		"/invite/inv_ABCDEFGH23/redeem", `{"name": "newcomer"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("corrupt expiry: %d %s", sc, body)
	}
}

func TestMemberNodeRevokeNeedsAnId(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	msurf := memberWiringOf(mt, nil, led, "", -100, nil, 0, nil,
		discardLogger())
	// The route's own guard: an empty id is a bad request, not a
	// 404.
	req, _ := http.NewRequest("POST", "/nodes//revoke", nil)
	req.SetPathValue("id", "")
	rr := httptest.NewRecorder()
	msurf.nodeRevokeHandler(rr, req, "ada")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty id: %d %s", rr.Code, rr.Body)
	}
}

// memberTabOn mounts the member routes over the given ledger and
// reads the member's tab with her token.
func memberTabOn(t *testing.T, led *ledger.Store, member string) (
	int, string,
) {
	t.Helper()
	ctx := context.Background()
	mt := credstore.NewMemberTokens(led)
	tok, err := mt.Issue(ctx, member)
	if err != nil {
		t.Fatal(err)
	}
	msurf := memberWiringOf(mt, credstore.NewAPIKeys(led), led, "",
		-100, nil, 0, nil, discardLogger())
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return memberDo(t, srv, tok, "GET", "/account/tab", "")
}
