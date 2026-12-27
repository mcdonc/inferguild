package main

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

type sweepFixture struct {
	sw    *sweepSweeper
	led   *ledger.Store
	clock *time.Time
}

func newSweepFixture(t *testing.T) *sweepFixture {
	ctx := context.Background()
	t.Helper()
	start := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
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

func sweepLogsOf(t *testing.T, led *ledger.Store) []ledger.SweepLogRow {
	ctx := context.Background()
	t.Helper()
	logs, err := led.SweepLogs(ctx)
	if err != nil {
		t.Fatalf("sweep logs: %v", err)
	}
	return logs
}

func TestSweepDaemonFeedsTheBox(t *testing.T) {
	ctx := context.Background()
	f := newSweepFixture(t)
	f.sw.sweepOnce()
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 1 {
		t.Fatalf("log rows after the first sweep = %d, want 1", len(logs))
	}
	if logs[0].Day != "2026-06-07T00:00:00Z" || logs[0].Groats != 5 {
		t.Errorf("log row = %+v, want the day's 5 groats", logs[0])
	}
	if bal, _ := f.led.Balance(ctx, "alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45", bal)
	}
	if bal, _ := f.led.Balance(ctx, ledger.BoxMember); bal != 5 {
		t.Errorf("box balance = %d, want 5", bal)
	}

	*f.clock = f.clock.Add(24 * time.Hour)
	f.sw.sweepOnce()
	logs = sweepLogsOf(t, f.led)
	if len(logs) != 2 {
		t.Fatalf("log rows after the second day = %d, want 2", len(logs))
	}
	if logs[1].Day != "2026-06-08T00:00:00Z" {
		t.Errorf("second log row = %q, want the next day's bucket", logs[1].Day)
	}

	if bal, _ := f.led.Balance(ctx, "alice"); bal != 41 {
		t.Errorf("alice balance = %d, want 41 after the second sweep", bal)
	}
	if bal, _ := f.led.Balance(ctx, ledger.BoxMember); bal != 9 {
		t.Errorf("box balance = %d, want 9", bal)
	}
}

func TestSweepDaemonRestartWithinTheDayDedups(t *testing.T) {
	ctx := context.Background()
	f := newSweepFixture(t)
	f.sw.sweepOnce()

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
	if bal, _ := f.led.Balance(ctx, "alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — the restart swept nothing", bal)
	}
}

func TestSweepDaemonSubDayInterval(t *testing.T) {
	f := newSweepFixture(t)
	f.sw.cfg.interval = 12 * time.Hour
	*f.clock = time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC)
	f.sw.sweepOnce()
	*f.clock = time.Date(2026, 6, 7, 14, 0, 0, 0, time.UTC)
	f.sw.sweepOnce()
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 2 {
		t.Fatalf("log rows = %d, want 2 (one per half-day)", len(logs))
	}
	if logs[1].Day != "2026-06-07T12:00:00Z" {
		t.Errorf("second bucket = %q, want noon", logs[1].Day)
	}

	*f.clock = time.Date(2026, 6, 7, 20, 0, 0, 0, time.UTC)
	f.sw.sweepOnce()
	if logs = sweepLogsOf(t, f.led); len(logs) != 2 {
		t.Errorf("log rows after the evening call = %d, want 2", len(logs))
	}
}

func TestSweepDaemonMultiDayCatchUp(t *testing.T) {
	f := newSweepFixture(t)
	f.sw.sweepOnce()
	*f.clock = f.clock.AddDate(0, 0, 3)
	f.sw.sweepOnce()
	logs := sweepLogsOf(t, f.led)
	if len(logs) != 2 {
		t.Fatalf("log rows = %d, want 2 — the catch-up sweeps once", len(logs))
	}
	if logs[1].Day != "2026-06-10T00:00:00Z" {
		t.Errorf("catch-up bucket = %q, want the day that opened", logs[1].Day)
	}
}

func TestSweepDaemonRetryRidesOutALock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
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
		_, _ = bconn.ExecContext(context.Background(), "COMMIT")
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
	logs, _ := led.SweepLogs(ctx)
	if len(logs) != 1 || logs[0].Day != day {
		t.Errorf("log rows = %+v, want the one bucket %s", logs, day)
	}
	if bal, _ := led.Balance(ctx, "alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — the retry landed the sweep", bal)
	}
}

func TestSweepDaemonRetryExhaustedLogsTheLoss(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}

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

	led2, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led2.Close()
	if logs, _ := led2.SweepLogs(ctx); len(logs) != 0 {
		t.Errorf("log rows = %d, want 0 — a lost bucket writes nothing", len(logs))
	}
}

func TestSweepRetryCancelDuringWait(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())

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

func TestSweepDaemonNoSurplusStillLogsTheDay(t *testing.T) {
	ctx := context.Background()
	f := newSweepFixture(t)

	if _, err := f.led.Gift(ctx,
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

func TestSweepDaemonCancelledWritesNothing(t *testing.T) {
	ctx := context.Background()
	f := newSweepFixture(t)
	f.sw.sweepOnce()
	deadCtx, cancel := context.WithCancel(context.Background())
	cancel()
	f.sw.ctx = deadCtx
	f.sw.sweepOnce()
	if logs := sweepLogsOf(t, f.led); len(logs) != 1 {
		t.Errorf("log rows after the cancelled sweep = %d, want 1", len(logs))
	}
	if bal, _ := f.led.Balance(ctx, "alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — "+
			"the cancelled sweep wrote nothing", bal)
	}
}

func TestSweepCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	defer led.Close()

	for _, args := range [][]string{
		{},
		{"extra", "--ledger", path},
		{"--ledger", path, "--slice-bp", "20000"},
		{"--ledger", path, "--interval", "0s"},
		{"--ledger", path, "--day", "junk"},
	} {
		if exit, _, _ := execGuildhall(
			t, append([]string{"sweep"}, args...)...,
		); exit != 2 {
			t.Errorf("sweep(%v) exit = %d, want 2", args, exit)
		}
	}

	code, out, _ := execGuildhall(t, "sweep",
		"--ledger", path, "--dry-run", "--slice-bp", "1000")
	if code != 0 {
		t.Fatalf("dry-run exit = %d, want 0", code)
	}
	if !strings.Contains(out, "preview") || !strings.Contains(out, "gives up 5") {
		t.Fatalf("dry-run output %q lacks the plan", out)
	}
	entries, _ := led.Entries(ctx)
	for _, e := range entries {
		if e.Kind == "sweep" {
			t.Fatal("dry-run wrote a sweep entry")
		}
	}

	code, out, _ = execGuildhall(t, "sweep",
		"--ledger", path, "--slice-bp", "1000")
	if code != 0 {
		t.Fatalf("sweep exit = %d, want 0", code)
	}
	if !strings.Contains(out, "written") || !strings.Contains(out, "5 groats") {
		t.Fatalf("sweep output %q lacks the feed", out)
	}
	if bal, _ := led.Balance(ctx, ledger.BoxMember); bal != 5 {
		t.Errorf("box balance = %d, want 5", bal)
	}

	code, _, errOut := execGuildhall(t, "sweep",
		"--ledger", path, "--slice-bp", "1000")
	if code != 0 {
		t.Fatalf("repeat sweep exit = %d, want 0", code)
	}
	if !strings.Contains(errOut, "already swept") {
		t.Fatalf("repeat stderr %q lacks the refusal", errOut)
	}

	past := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
	code, out, _ = execGuildhall(t, "sweep",
		"--ledger", path, "--day", past, "--slice-bp", "1000")
	if code != 0 {
		t.Fatalf("backfill exit = %d, want 0", code)
	}
	if !strings.Contains(out, "no member has a surplus") {
		t.Fatalf("backfill output %q lacks the quiet day", out)
	}
	logs, _ := led.SweepLogs(ctx)
	if len(logs) != 2 {
		t.Errorf("log rows = %d, want 2 (today's feed + the backfill)", len(logs))
	}

	fresh := filepath.Join(t.TempDir(), "fresh.db")
	if exit, _, _ := execGuildhall(t, "sweep",
		"--ledger", fresh, "--day", "junk",
	); exit != 2 {
		t.Errorf("junk-day sweep exit = %d, want 2", exit)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Errorf("rejected --day created the ledger file: %v", err)
	}
}

func TestSweepLogRoute(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Sweep(ctx, ledger.SweepOpts{
		Day: "2026-06-07T00:00:00Z", Interval: "24h0m0s",
		SliceBP: 1000, Now: time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if err := led.SetSweepOptOut(
		ctx,
		"alice",
		"the assembly's decision",
	); err != nil {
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

func TestSweepOptOutCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	defer led.Close()

	code, _, _ := execGuildhall(t, "member", "opt-out",
		"alice", "--reason", "the assembly's decision",
		"--ledger", path)
	if code != 0 {
		t.Fatalf("opt-out exit = %d, want 0", code)
	}
	events, _ := led.Events(ctx, "alice")
	if len(events) != 1 || events[0].Kind != ledger.EventSweepOptOut ||
		events[0].Detail != "the assembly's decision" {
		t.Fatalf("alice events = %+v, want the recorded decision", events)
	}
	code, _, _ = execGuildhall(t, "sweep",
		"--ledger", path, "--slice-bp", "1000")
	if code != 0 {
		t.Fatalf("sweep exit = %d, want 0", code)
	}
	if bal, _ := led.Balance(ctx, "alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50 — the opt-out holds", bal)
	}

	code, _, _ = execGuildhall(t, "member", "opt-in",
		"alice", "--reason", "the assembly reconsiders",
		"--ledger", path)
	if code != 0 {
		t.Fatalf("opt-in exit = %d, want 0", code)
	}
	if out, _ := led.SweepOptOuts(ctx); len(out) != 0 {
		t.Errorf("opt-outs = %v, want empty after the opt-in", out)
	}
	tomorrow := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")
	code, _, _ = execGuildhall(t, "sweep",
		"--ledger", path, "--day", tomorrow, "--slice-bp", "1000")
	if code != 0 {
		t.Fatalf("post-opt-in sweep exit = %d, want 0", code)
	}
	if bal, _ := led.Balance(ctx, "alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45 — the opt-in restored the sweep", bal)
	}

	if exit, _, _ := execGuildhall(t, "member", "opt-out",
		"alice", "bob", "--reason", "x", "--ledger", path,
	); exit != 2 {
		t.Errorf("stray-word opt-out exit = %d, want 2", exit)
	}

	if exit, _, _ := execGuildhall(t, "member", "opt-out",
		"alice", "--ledger", path,
	); exit != 2 {
		t.Errorf("opt-out without a reason exit = %d, want 2", exit)
	}
}
