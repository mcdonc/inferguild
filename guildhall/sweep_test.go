package main

// The daily sweep's hall half (#265): the timed loop over a moveable
// clock and the real ledger store under it — the boot catch-up, the
// day rollover, and the restart dedup the log's primary key promises
// — plus the hand-run verb's preview, feed, and backfill, and the
// public log route. The lane proves the wiring live; this file
// proves the decisions.

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// sweepFixture is one test's world: a real ledger, a moveable clock,
// and the sweeper over them — alice holding 50 groats of credit.
type sweepFixture struct {
	sw    *sweepSweeper
	led   *ledger.Store
	clock *time.Time
}

// newSweepFixture builds the world at Sun Jun 7 2026 12:00 UTC with
// alice credited 50: one sweep of a ten percent slice moves 5 groats
// into the box.
func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	start := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	f := &sweepFixture{led: led, clock: &start}
	f.sw = &sweepSweeper{
		led: led,
		cfg: sweepCfg{
			interval: 24 * time.Hour,
			sliceBP:  1000,
			keepBack: 0,
		},
		now: func() time.Time { return *f.clock },
		log: slog.New(slog.DiscardHandler),
	}
	return f
}

// sweepLogsOf reads the store's log rows, failing the test on error.
func sweepLogsOf(t *testing.T, led *ledger.Store) []ledger.SweepLogRow {
	t.Helper()
	logs, err := led.SweepLogs()
	if err != nil {
		t.Fatalf("sweep logs: %v", err)
	}
	return logs
}

// TestSweepDaemonFeedsTheBox pins the loop's cadence: the sweep runs
// at boot, the next day's bucket sweeps again, and every run feeds
// the box and writes the log.
func TestSweepDaemonFeedsTheBox(t *testing.T) {
	f := newSweepFixture(t)
	f.sw.sweepOnce()
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 1 {
		t.Fatalf("log rows after the first sweep = %d, want 1", len(logs))
	}
	if logs[0].Day != "2026-06-07T00:00:00Z" || logs[0].Groats != 5 {
		t.Errorf("log row = %+v, want the day's 5 groats", logs[0])
	}
	if bal, _ := f.led.Balance("alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45", bal)
	}
	if bal, _ := f.led.Balance(ledger.BoxMember); bal != 5 {
		t.Errorf("box balance = %d, want 5", bal)
	}
	// The next day opens a new bucket: the sweep runs again.
	*f.clock = f.clock.Add(24 * time.Hour)
	f.sw.sweepOnce()
	logs = sweepLogsOf(t, f.led)
	if len(logs) != 2 {
		t.Fatalf("log rows after the second day = %d, want 2", len(logs))
	}
	if logs[1].Day != "2026-06-08T00:00:00Z" {
		t.Errorf("second log row = %q, want the next day's bucket", logs[1].Day)
	}
	// Alice still holds 45: the second sweep takes 4 (ten percent
	// of what remains), and the box holds 9.
	if bal, _ := f.led.Balance("alice"); bal != 41 {
		t.Errorf("alice balance = %d, want 41 after the second sweep", bal)
	}
	if bal, _ := f.led.Balance(ledger.BoxMember); bal != 9 {
		t.Errorf("box balance = %d, want 9", bal)
	}
}

// TestSweepDaemonRestartWithinTheDayDedups pins the restart
// contract: a sweep inside an already-swept bucket writes nothing —
// the log's primary key is the gate, the absence records' dedup
// applied to money.
func TestSweepDaemonRestartWithinTheDayDedups(t *testing.T) {
	f := newSweepFixture(t)
	f.sw.sweepOnce()
	// The hall restarts the same evening: a fresh sweeper over the
	// same store, same day, later hour.
	restart := &sweepSweeper{
		led: f.led,
		cfg: f.sw.cfg,
		now: func() time.Time {
			return f.clock.Add(6 * time.Hour)
		},
		log: slog.New(slog.DiscardHandler),
	}
	restart.sweepOnce()
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 1 {
		t.Errorf("log rows after the restart = %d, want 1 — "+
			"each interval is swept once", len(logs))
	}
	if bal, _ := f.led.Balance("alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — the restart swept nothing", bal)
	}
}

// TestSweepDaemonSubDayInterval pins the configurable interval: a
// twelve-hour interval splits the day into two buckets, and a call
// inside an already-swept bucket — however it got there — sweeps
// nothing.
func TestSweepDaemonSubDayInterval(t *testing.T) {
	f := newSweepFixture(t)
	f.sw.cfg.interval = 12 * time.Hour
	*f.clock = time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC)
	f.sw.sweepOnce() // bucket: midnight
	*f.clock = time.Date(2026, 6, 7, 14, 0, 0, 0, time.UTC)
	f.sw.sweepOnce() // bucket: noon — a second sweep the same day
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 2 {
		t.Fatalf("log rows = %d, want 2 (one per half-day)", len(logs))
	}
	if logs[1].Day != "2026-06-07T12:00:00Z" {
		t.Errorf("second bucket = %q, want noon", logs[1].Day)
	}
	// The evening is still the noon bucket: nothing sweeps again.
	*f.clock = time.Date(2026, 6, 7, 20, 0, 0, 0, time.UTC)
	f.sw.sweepOnce()
	if logs = sweepLogsOf(t, f.led); len(logs) != 2 {
		t.Errorf("log rows after the evening call = %d, want 2", len(logs))
	}
}

// TestSweepDaemonMultiDayCatchUp pins the catch-up policy: the hall
// was down for three days; the sweep that runs covers the bucket
// that opened, once — the days missed stay missed, and the log shows
// the gap as a fact about uptime, not about surpluses.
func TestSweepDaemonMultiDayCatchUp(t *testing.T) {
	f := newSweepFixture(t)
	f.sw.sweepOnce()                    // the first day swept
	*f.clock = f.clock.AddDate(0, 0, 3) // down for three days
	f.sw.sweepOnce()                    // the catch-up: the day that opened, once
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 2 {
		t.Fatalf("log rows = %d, want 2 — the catch-up sweeps once", len(logs))
	}
	if logs[1].Day != "2026-06-10T00:00:00Z" {
		t.Errorf("catch-up bucket = %q, want the day that opened", logs[1].Day)
	}
}

// TestSweepDaemonRetryRidesOutALock pins the retry posture: a sweep
// that fails on a transient write lock retries the same bucket and
// lands it once the lock clears. A second connection holds the write
// lock — the shape of a second hall mid-write — so the first attempt
// fails on the lock at once; the retry waits out the hold and writes.
// Without the retry the sweep would have returned an error with no
// log row. The first attempt's failure is structural, not timing
// luck: the sweep writes inside a deferred transaction that has
// already read, and under WAL that shape declines the busy-handler
// wait, so the write fails at once while the hold is up. The
// elapsed floor corroborates the retry: a first-attempt success
// would return in ~0ms, the retry path in >= the delay.
func TestSweepDaemonRetryRidesOutALock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}

	// The blocker: a second connection holding the write lock, the
	// shape of a second hall mid-write. The first attempt meets it;
	// the hold clears before the retry fires.
	blocker, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open blocker: %v", err)
	}
	bconn, err := blocker.Conn(context.Background())
	if err != nil {
		t.Fatalf("blocker conn: %v", err)
	}
	if _, err := bconn.ExecContext(
		context.Background(), "BEGIN IMMEDIATE",
	); err != nil {
		t.Fatalf("blocker BEGIN IMMEDIATE: %v", err)
	}
	release := time.AfterFunc(30*time.Millisecond, func() {
		bconn.ExecContext(context.Background(), "COMMIT")
		bconn.Close()
		blocker.Close()
	})
	t.Cleanup(func() { release.Stop() })

	day := ledger.SweepDay(time.Now(), 24*time.Hour)
	var buf strings.Builder
	sw := &sweepSweeper{
		led:        led,
		cfg:        sweepCfg{interval: 24 * time.Hour, sliceBP: 1000},
		retries:    1,
		retryDelay: 100 * time.Millisecond,
		now:        time.Now,
		log:        slog.New(slog.NewTextHandler(&buf, nil)),
		ctx:        context.Background(),
	}
	start := time.Now()
	sw.sweepOnce()
	elapsed := time.Since(start)

	// The retry ran: the first attempt failed on the lock and the
	// second waited out the hold. A first-attempt success would be
	// back in microseconds.
	if elapsed < 80*time.Millisecond {
		t.Errorf("sweep returned in %s — the retry path did not run", elapsed)
	}
	out := buf.String()
	if !strings.Contains(out, "sweep written") {
		t.Errorf("log lacks 'sweep written': %s", out)
	}
	if strings.Contains(out, "loses its sweep") {
		t.Errorf("log reports a lost sweep despite the retry: %s", out)
	}
	logs, _ := led.SweepLogs()
	if len(logs) != 1 || logs[0].Day != day {
		t.Errorf("log rows = %+v, want the one bucket %s", logs, day)
	}
	if bal, _ := led.Balance("alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — the retry landed the sweep", bal)
	}
}

// TestSweepDaemonRetryExhaustedLogsTheLoss pins the bound: a sweep
// that keeps failing loses its bucket after a bounded number of
// attempts, with a loud line pointing at the backfill — and writes
// no log row for the lost bucket.
func TestSweepDaemonRetryExhaustedLogsTheLoss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	// The closed store fails every attempt at once: the retry bound
	// is what the test exercises, not the failure's cause.
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
	start := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	var buf strings.Builder
	sw := &sweepSweeper{
		led:        led,
		cfg:        sweepCfg{interval: 24 * time.Hour, sliceBP: 1000},
		retries:    2,
		retryDelay: time.Millisecond,
		now:        func() time.Time { return start },
		log:        slog.New(slog.NewTextHandler(&buf, nil)),
	}
	sw.sweepOnce()
	out := buf.String()
	if !strings.Contains(out, "loses its sweep") {
		t.Errorf("log lacks the loss line: %s", out)
	}
	if !strings.Contains(out, "attempts=3") {
		t.Errorf("log lacks the attempt count (retries+1 = 3): %s", out)
	}
	// The lost bucket writes no row: the reopened store's log is
	// empty.
	led2, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led2.Close()
	if logs, _ := led2.SweepLogs(); len(logs) != 0 {
		t.Errorf("log rows = %d, want 0 — a lost bucket writes nothing", len(logs))
	}
}

// TestSweepRetryCancelDuringWait pins the shutdown posture: the wait
// between retries is cancellable, so a sweep stopped mid-retry
// returns where the hall stops — silently, the shutdown winning over
// the error line.
func TestSweepRetryCancelDuringWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	// The cancel lands mid-wait: the first attempt fails at once
	// (the closed store), the wait is 300ms, the cancel at 50ms.
	stop := time.AfterFunc(50*time.Millisecond, cancel)
	t.Cleanup(func() { stop.Stop(); cancel() })
	var buf strings.Builder
	sw := &sweepSweeper{
		led:        led,
		cfg:        sweepCfg{interval: 24 * time.Hour, sliceBP: 1000},
		retries:    5,
		retryDelay: 300 * time.Millisecond,
		now:        time.Now,
		log:        slog.New(slog.NewTextHandler(&buf, nil)),
		ctx:        ctx,
	}
	start := time.Now()
	sw.sweepOnce()
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("sweep waited %s — the cancel did not cut the wait short", elapsed)
	}
	if out := buf.String(); strings.Contains(out, "loses its sweep") {
		t.Errorf("log reports a loss despite the shutdown: %s", out)
	}
}

// TestSweepDaemonNoSurplusStillLogsTheDay pins the books-open
// promise: a day with no positive balance still writes its log row —
// the log records the interval swept, and a quiet day is a fact the
// assembly's review should see.
func TestSweepDaemonNoSurplusStillLogsTheDay(t *testing.T) {
	f := newSweepFixture(t)
	// Gift alice's credit into the box: the box is the receiver,
	// never the giver, so no member holds a surplus and the day is
	// quiet.
	if _, err := f.led.Gift(
		"alice", ledger.BoxMember, 50, "donation", -100,
	); err != nil {
		t.Fatalf("gift: %v", err)
	}
	f.sw.sweepOnce()
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 1 {
		t.Fatalf("log rows = %d, want 1 — "+
			"the day is logged whatever moved", len(logs))
	}
	if logs[0].Members != 0 || logs[0].Groats != 0 {
		t.Errorf("log row = %+v, want a quiet day's zeros", logs[0])
	}
}

// TestSweepDaemonCancelledWritesNothing pins the shutdown join: a
// cancelled sweep writes nothing, the way the absence sweep's does.
func TestSweepDaemonCancelledWritesNothing(t *testing.T) {
	f := newSweepFixture(t)
	f.sw.sweepOnce()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.sw.ctx = ctx
	f.sw.sweepOnce()
	if logs := sweepLogsOf(t, f.led); len(logs) != 1 {
		t.Errorf("log rows after the cancelled sweep = %d, want 1", len(logs))
	}
	if bal, _ := f.led.Balance("alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — "+
			"the cancelled sweep wrote nothing", bal)
	}
}

// TestSweepCLI pins the hand-run verb: the usage refusals, the
// preview that writes nothing, the feed that does, the already-swept
// refusal, and the backfill of a day the journal holds no credit
// for.
func TestSweepCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	defer led.Close()

	// No ledger named is a usage refusal, as is a stray word, a
	// slice beyond the basis points, a non-positive interval, and a
	// day that is not a day.
	for _, args := range [][]string{
		{},
		{"extra", "--ledger", path},
		{"--ledger", path, "--slice-bp", "20000"},
		{"--ledger", path, "--interval", "0s"},
		{"--ledger", path, "--day", "junk"},
	} {
		if exit := runSweep(discardLog(), args); exit != 2 {
			t.Errorf("runSweep(%v) exit = %d, want 2", args, exit)
		}
	}

	// The preview computes the plan and writes nothing.
	out := captureOutput(t, func() {
		if exit := runSweep(discardLog(), []string{
			"--ledger", path, "--dry-run", "--slice-bp", "1000",
		}); exit != 0 {
			t.Fatalf("dry-run exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "preview") || !strings.Contains(out, "gives up 5") {
		t.Fatalf("dry-run output %q lacks the plan", out)
	}
	entries, _ := led.Entries()
	for _, e := range entries {
		if e.Kind == "sweep" {
			t.Fatal("dry-run wrote a sweep entry")
		}
	}

	// The real feed moves the groats and writes the log.
	out = captureOutput(t, func() {
		if exit := runSweep(discardLog(), []string{
			"--ledger", path, "--slice-bp", "1000",
		}); exit != 0 {
			t.Fatalf("sweep exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "written") || !strings.Contains(out, "5 groats") {
		t.Fatalf("sweep output %q lacks the feed", out)
	}
	if bal, _ := led.Balance(ledger.BoxMember); bal != 5 {
		t.Errorf("box balance = %d, want 5", bal)
	}

	// The same day again: the log stands, the exit is clean.
	out = captureOutput(t, func() {
		if exit := runSweep(captureLog(), []string{
			"--ledger", path, "--slice-bp", "1000",
		}); exit != 0 {
			t.Fatalf("repeat sweep exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "already swept") {
		t.Fatalf("repeat output %q lacks the refusal", out)
	}

	// The backfill of a day two days back: the journal holds no
	// credit as it stood then, so the sweep finds no surplus — and
	// still logs the day.
	past := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
	out = captureOutput(t, func() {
		if exit := runSweep(discardLog(), []string{
			"--ledger", path, "--day", past, "--slice-bp", "1000",
		}); exit != 0 {
			t.Fatalf("backfill exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "no member has a surplus") {
		t.Fatalf("backfill output %q lacks the quiet day", out)
	}
	logs, _ := led.SweepLogs()
	if len(logs) != 2 {
		t.Errorf("log rows = %d, want 2 (today's feed + the backfill)", len(logs))
	}
	// A rejected --day leaves no store file behind: the day is
	// resolved before the ledger opens, so a usage refusal never
	// creates-and-migrates a database.
	fresh := filepath.Join(t.TempDir(), "fresh.db")
	if exit := runSweep(discardLog(), []string{
		"--ledger", fresh, "--day", "junk",
	}); exit != 2 {
		t.Errorf("junk-day sweep exit = %d, want 2", exit)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Errorf("rejected --day created the ledger file: %v", err)
	}
}

// TestSweepLogRoute pins the public surface: the log's rows, the
// settings each ran under, and the exemptions, as JSON — and the
// method refusal beside it.
func TestSweepLogRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Sweep(ledger.SweepOpts{
		Day: "2026-06-07T00:00:00Z", Interval: "24h0m0s",
		SliceBP: 1000, Now: time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if err := led.SetSweepOptOut("alice", "the assembly's decision"); err != nil {
		t.Fatalf("opt-out: %v", err)
	}

	h := sweepLogHandler(led)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sweeps", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sweeps = %d, want 200", rec.Code)
	}
	var body struct {
		Sweeps []struct {
			Day      string `json:"day"`
			TS       string `json:"ts"`
			Interval string `json:"interval"`
			SliceBP  int64  `json:"slice_bp"`
			KeepBack int64  `json:"keep_back"`
			Members  int64  `json:"members"`
			Groats   int64  `json:"groats"`
		} `json:"sweeps"`
		OptOuts []string `json:"opt_outs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /sweeps: %v — body %q", err, rec.Body.String())
	}
	if len(body.Sweeps) != 1 || body.Sweeps[0].Day != "2026-06-07T00:00:00Z" ||
		body.Sweeps[0].Groats != 5 || body.Sweeps[0].Members != 1 {
		t.Fatalf("sweeps = %+v, want the day's row", body.Sweeps)
	}
	if len(body.OptOuts) != 1 || body.OptOuts[0] != "alice" {
		t.Errorf("opt_outs = %v, want [alice]", body.OptOuts)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sweeps", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /sweeps = %d, want 405", rec.Code)
	}
}

// TestSweepOptOutCLI pins the assembly's recording verbs end to end:
// opt-out exempts the member from the next sweep, opt-in ends the
// exemption, and the decision's reason rides the member's events.
func TestSweepOptOutCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	defer led.Close()

	// The opt-out: the decision is the record, and the sweep skips
	// the member.
	captureOutput(t, func() {
		if exit := runMember(discardLog(), []string{
			"opt-out", "alice", "--reason", "the assembly's decision",
			"--ledger", path,
		}); exit != 0 {
			t.Fatalf("opt-out exit = %d, want 0", exit)
		}
	})
	events, _ := led.Events("alice")
	if len(events) != 1 || events[0].Kind != ledger.EventSweepOptOut ||
		events[0].Detail != "the assembly's decision" {
		t.Fatalf("alice events = %+v, want the recorded decision", events)
	}
	captureOutput(t, func() {
		if exit := runSweep(discardLog(), []string{
			"--ledger", path, "--slice-bp", "1000",
		}); exit != 0 {
			t.Fatalf("sweep exit = %d, want 0", exit)
		}
	})
	if bal, _ := led.Balance("alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50 — the opt-out holds", bal)
	}

	// The opt-in ends the exemption: the next day's sweep takes the
	// slice again.
	captureOutput(t, func() {
		if exit := runMember(discardLog(), []string{
			"opt-in", "alice", "--reason", "the assembly reconsiders",
			"--ledger", path,
		}); exit != 0 {
			t.Fatalf("opt-in exit = %d, want 0", exit)
		}
	})
	if out, _ := led.SweepOptOuts(); len(out) != 0 {
		t.Errorf("opt-outs = %v, want empty after the opt-in", out)
	}
	tomorrow := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")
	captureOutput(t, func() {
		if exit := runSweep(discardLog(), []string{
			"--ledger", path, "--day", tomorrow, "--slice-bp", "1000",
		}); exit != 0 {
			t.Fatalf("post-opt-in sweep exit = %d, want 0", exit)
		}
	})
	if bal, _ := led.Balance("alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — the opt-in restored the sweep", bal)
	}
	// A stray word to the opt-out verb is a refusal, not a silent
	// ignore: the decision names one member.
	if exit := runMember(discardLog(), []string{
		"opt-out", "alice", "bob", "--reason", "x", "--ledger", path,
	}); exit != 2 {
		t.Errorf("stray-word opt-out exit = %d, want 2", exit)
	}
	// A missing reason is not a decision: the verb refuses.
	if exit := runMember(discardLog(), []string{
		"opt-out", "alice", "--ledger", path,
	}); exit != 2 {
		t.Errorf("opt-out without a reason exit = %d, want 2", exit)
	}
}
