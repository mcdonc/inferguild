// The daily sweep (#265): the guildhall's feed of the common box,
// on a timer. Positive balances give up their surplus slice once per
// interval — daily by default, the assembly's knob — and the hall
// executes: one journal entry per member into the box, one row on
// the public sweep log, the books open every day. The assembly's
// job is the monthly review — the log, the totals, the exemptions,
// the box's depth trajectory — not the sweep itself.
//
// The sweep is idempotent across restarts the way the absence
// episodes are: the interval bucket is the dedup key, the sweep_log
// day's primary key the gate. A restart inside a swept interval
// finds the bucket taken and sweeps nothing; a restart across a day
// boundary catches up with one sweep of the day that just opened —
// the sweep is a function of the present, so one catch-up sweep is
// the whole truth, not a replay of the days missed. The hand-run
// verb stays for the founder: `guildhall sweep --dry-run` previews
// the plan with the books open, and `--day` backfills a day the
// hall missed by replaying the journal as that day closed.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// Defaults: the sweep runs daily, takes one percent of each surplus
// above the keep-back, and keeps nothing back. The interval is the
// assembly's number and the issue's own open question — "we confirm
// or correct that default as the site runs" — so every timing and
// rate is a flag, injectable like the doorbell's.
const (
	defaultSweepInterval = 24 * time.Hour
	defaultSweepSliceBP  = 100
	defaultSweepKeepBack = 0
)

// sweepCfg is the sweep's flags (#265): the interval, the slice in
// basis points, and the keep-back. The assembly sets them; the
// guildhall executes.
type sweepCfg struct {
	interval time.Duration // the time between sweeps
	sliceBP  int64         // basis points of each surplus given up
	keepBack int64         // groats of balance exempt from sweeping
}

// addSweepFlags declares #265's flags on the process flag set and
// returns the resolved values.
func addSweepFlags() *sweepCfg {
	c := &sweepCfg{}
	flag.DurationVar(&c.interval, "sweep-interval", defaultSweepInterval,
		"how often the common box is fed (#265): the time between "+
			"sweeps of the positive balances (default 24h — daily; the "+
			"assembly sets the interval, the hall executes, and each "+
			"interval is swept once)",
	)
	flag.Int64Var(&c.sliceBP, "sweep-slice-bp", defaultSweepSliceBP,
		"basis points of each positive surplus the sweep gives up to "+
			"the common box (#265): 100 is one percent (default 100; 0 "+
			"stops the giving, and the log still records the day)",
	)
	flag.Int64Var(&c.keepBack, "sweep-keepback", defaultSweepKeepBack,
		"groats of balance kept exempt from the sweep (#265): each "+
			"member's first keep-back groats are never swept (default 0; "+
			"the assembly's number)",
	)
	return c
}

// validate refuses the misconfigurations an interval, a slice, or a
// keep-back cannot mean: a non-positive interval sweeps every
// instant, a slice outside 0..10000 basis points is not a slice of
// the surplus, and a negative keep-back is a typo.
func (c *sweepCfg) validate() error {
	if c.interval <= 0 {
		return fmt.Errorf(
			"--sweep-interval is %s; the sweep interval must be positive — "+
				"each interval is swept once, and a non-positive interval "+
				"sweeps every instant",
			c.interval,
		)
	}
	if c.sliceBP < 0 || c.sliceBP > 10000 {
		return fmt.Errorf(
			"--sweep-slice-bp is %d; the slice is basis points of the "+
				"surplus, one of 0 to 10000 (100 is one percent)",
			c.sliceBP,
		)
	}
	if c.keepBack < 0 {
		return fmt.Errorf(
			"--sweep-keepback is %d; a balance kept exempt is not negative",
			c.keepBack,
		)
	}
	return nil
}

// sweepSweeper is the sweep's wired shape: the ledger that holds the
// balances and the log, the settings, the retry posture, and the
// clock. Built once at boot; nil (no ledger) sweeps nothing. ctx is
// the shutdown handle startSweepLoop installs; nil (the tests drive
// sweepOnce directly) never stops a sweep.
type sweepSweeper struct {
	led        *ledger.Store
	cfg        sweepCfg
	retries    int
	retryDelay time.Duration
	now        func() time.Time
	log        *slog.Logger
	ctx        context.Context
}

// stopped reads whether shutdown cancelled this sweep.
func (s *sweepSweeper) stopped() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

// sweepRetries and sweepRetryDelay are the failed-sweep retry
// posture: the next tick is a different bucket, so a failed sweep
// retries the same bucket on a short delay instead of losing the
// day's sweep to a transient lock. A sweep that keeps failing loses
// its bucket with a loud line — the founder's backfill is the
// repair.
const (
	sweepRetries    = 5
	sweepRetryDelay = time.Minute
)

// sweepSweeperOf builds the sweeper from the hall's wiring. The
// sweep needs nothing but the ledger — no registry, no catalog, no
// mail — so it is the simplest of the hall's timed loops.
func sweepSweeperOf(
	led *ledger.Store,
	cfg sweepCfg,
	log *slog.Logger,
) *sweepSweeper {
	if led == nil {
		return nil
	}
	return &sweepSweeper{
		led:        led,
		cfg:        cfg,
		retries:    sweepRetries,
		retryDelay: sweepRetryDelay,
		now:        time.Now,
		log:        log,
	}
}

// every is the interval the loop actually runs on: the flag's value,
// or the daily default when the harness builds a zero cfg (the
// absence sweep's clamp, applied to money).
func (c sweepCfg) every() time.Duration {
	if c.interval <= 0 {
		return defaultSweepInterval
	}
	return c.interval
}

// startSweepLoop runs the sweep on its interval until the context
// cancels, and returns the cancel plus a channel that closes when
// the in-flight sweep has returned — shutdown joins it, so the
// ledger never closes under a live sweep. The first sweep runs at
// boot: a restart across a day boundary catches up with the day
// that opened while the hall was down, and the log's primary key
// makes the catch-up a no-op inside an interval already swept. Nil
// (no ledger) mounts nothing.
func startSweepLoop(
	s *sweepSweeper,
) (context.CancelFunc, <-chan struct{}) {
	if s == nil {
		return func() {}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.ctx = ctx
	go func() {
		defer close(done)
		s.sweepOnce()
		ticker := time.NewTicker(s.cfg.every())
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.sweepOnce()
			}
		}
	}()
	return cancel, done
}

// sweepOnce runs one pass of the sweep: the bucket the clock falls
// in, and the sweep of it. A failed sweep retries the same bucket —
// the next tick is a different bucket, so "the next tick retries"
// would lose the day's sweep to a transient lock. The retries are
// bounded; a sweep that keeps failing loses its bucket with a loud
// line, and the founder's backfill ('guildhall sweep --day') is the
// repair. An already-swept bucket is not a failure.
func (s *sweepSweeper) sweepOnce() {
	if s.stopped() {
		return
	}
	day := ledger.SweepDay(s.now(), s.cfg.every())
	for attempt := 0; ; attempt++ {
		err := s.sweepBucket(day)
		if err == nil {
			return
		}
		if attempt >= s.retries {
			s.log.Error("sweep failed — the interval loses its sweep; "+
				"the founder can backfill it with 'guildhall sweep --day'",
				"day", day, "err", err, "attempts", attempt+1)
			return
		}
		if !s.sleepBeforeRetry() {
			return
		}
	}
}

// sweepBucket sweeps one bucket: the plan over the journal, the
// entries, and the log row. An already-swept bucket is a success —
// the log stands, and there is nothing to retry.
func (s *sweepSweeper) sweepBucket(day string) error {
	res, err := s.led.Sweep(ledger.SweepOpts{
		Day:      day,
		Interval: s.cfg.every().String(),
		SliceBP:  s.cfg.sliceBP,
		KeepBack: s.cfg.keepBack,
		Now:      s.now(),
	})
	if err != nil {
		if errors.Is(err, ledger.ErrSweepLogged) {
			s.log.Info("sweep: the interval is already swept — the log stands",
				"day", day)
			return nil
		}
		return err
	}
	s.log.Info("sweep written",
		"day", day, "members", len(res.Lines),
		"groats", res.Total, "box", res.BoxAfter)
	return nil
}

// sleepBeforeRetry waits out the delay between attempts on the same
// bucket, and reads false when shutdown cancelled the wait — the
// sweep stops where the hall stops.
func (s *sweepSweeper) sleepBeforeRetry() bool {
	if s.ctx == nil {
		return true
	}
	select {
	case <-s.ctx.Done():
		return false
	case <-time.After(s.retryDelay):
		return true
	}
}

// sweepNote is the boot line's sweep segment (#265): the interval,
// the slice, and the keep-back in force — the interval the loop
// actually runs on, clamped like the loop's own.
func sweepNote(cfg sweepCfg) string {
	return "; sweep every " + cfg.every().String() + ": " +
		strconv.FormatInt(cfg.sliceBP, 10) + "bp of the surplus above " +
		strconv.FormatInt(cfg.keepBack, 10) + " kept back"
}

// runSweep implements "guildhall sweep": the hand-run sweep — the
// founder's preview with the books open (--dry-run), the day's feed
// run by hand, and the backfill of a day the hall missed (--day,
// which replays the journal as that day closed). The verb mirrors
// the daemon's flags: the same interval, slice, and keep-back the
// hall runs under, so a manual sweep lands in the same bucket the
// daemon would. The hand-run verb has no retry: a transient lock
// surfaces as an error and the founder runs it again — the log's
// dedup keeps a second run honest.
func runSweep(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("guildhall sweep", flag.ContinueOnError)
	ledgerPath := fs.String(
		"ledger",
		"",
		"path to the ledger store (required)",
	)
	dryRun := fs.Bool(
		"dry-run",
		false,
		"show the plan and write nothing — the preview with the books open",
	)
	dayFlag := fs.String(
		"day",
		"",
		"sweep this UTC day (YYYY-MM-DD) — the backfill: replays the "+
			"journal as the day closed, for a day the hall missed; the "+
			"exemptions are read as they stand now",
	)
	interval := fs.Duration(
		"interval",
		defaultSweepInterval,
		"the sweep interval the daemon runs under — the bucket the day "+
			"falls in (default 24h)",
	)
	sliceBP := fs.Int64(
		"slice-bp",
		defaultSweepSliceBP,
		"basis points of each surplus above the keep-back (100 = 1%; default 100)",
	)
	keepBack := fs.Int64(
		"keepback",
		defaultSweepKeepBack,
		"groats of balance kept exempt from the sweep (default 0)",
	)
	fs.Usage = usageSweep
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !validateSweepFlags(fs, *ledgerPath, *interval, *sliceBP,
		*keepBack) {
		usageSweep()
		return 2
	}
	// The day is resolved before the ledger opens: a bad --day must
	// not leave a created-and-migrated store file behind on a
	// usage refusal.
	now := time.Now()
	day, cutoff, code := sweepWindow(log, *dayFlag, *interval, now)
	if code != 0 {
		return code
	}
	s, err := ledger.Open(*ledgerPath)
	if err != nil {
		log.Error("guildhall: sweep: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	res, err := s.Sweep(ledger.SweepOpts{
		Day:      day,
		Interval: interval.String(),
		SliceBP:  *sliceBP,
		KeepBack: *keepBack,
		Now:      now,
		Cutoff:   cutoff,
		Dry:      *dryRun,
	})
	if err != nil {
		if errors.Is(err, ledger.ErrSweepLogged) {
			log.Info("guildhall: sweep: the day is already swept — the log "+
				"stands, each interval is swept once", "day", day)
			return 0
		}
		log.Error("guildhall: sweep", "err", err)
		return 1
	}
	printSweep(res, *dryRun)
	return 0
}

// validateSweepFlags refuses the misconfigurations the verb's flags
// cannot mean: a stray word, no ledger, a non-positive interval, a
// slice outside the basis points, a negative keep-back.
func validateSweepFlags(
	fs *flag.FlagSet,
	ledgerPath string,
	interval time.Duration,
	sliceBP, keepBack int64,
) bool {
	if fs.NArg() > 0 || ledgerPath == "" || interval <= 0 ||
		sliceBP < 0 || sliceBP > 10000 || keepBack < 0 {
		return false
	}
	return true
}

// sweepWindow resolves the bucket the sweep covers: the day the
// clock falls in, or the --day backfill's day with the journal's
// as-of cutoff at the bucket's own close (SweepWindow derives the
// pair together, so the replay window and the bucket agree whatever
// the interval). A day that is not a day is a usage refusal; a day
// in the future is the operator's call — it sweeps the present
// state early, and the log's dedup keeps the daemon from sweeping
// the bucket twice.
func sweepWindow(
	log *slog.Logger,
	dayFlag string, interval time.Duration, now time.Time,
) (day string, cutoff time.Time, code int) {
	if dayFlag == "" {
		return ledger.SweepDay(now, interval), cutoff, 0
	}
	d, err := time.Parse("2006-01-02", dayFlag)
	if err != nil {
		log.Error("guildhall: sweep: --day wants a UTC day as YYYY-MM-DD",
			"day", dayFlag)
		return "", cutoff, 2
	}
	day, cutoff = ledger.SweepWindow(d, interval)
	return day, cutoff, 0
}

// printSweep reports the sweep's outcome: the plan in preview, the
// feed in the books, and the box's depth either way.
func printSweep(res ledger.SweepResult, dry bool) {
	if dry {
		fmt.Printf("guildhall: sweep preview for %s — nothing written\n",
			res.Day)
	} else {
		fmt.Printf("guildhall: sweep for %s written\n", res.Day)
	}
	for _, line := range res.Lines {
		fmt.Printf("  %s: balance %d, gives up %d → the box\n",
			line.Member, line.Balance, line.Swept)
	}
	if len(res.Lines) == 0 {
		fmt.Println("  no member has a surplus above the keep-back — " +
			"the log still records the day")
	}
	if dry {
		fmt.Printf("guildhall: %d member(s), %d groats — the box would hold %d\n",
			len(res.Lines), res.Total, res.BoxAfter)
	} else {
		fmt.Printf("guildhall: %d member(s), %d groats into the box — it holds %d\n",
			len(res.Lines), res.Total, res.BoxAfter)
	}
}

func usageSweep() {
	fmt.Fprintln(os.Stderr,
		"usage: guildhall sweep [--ledger <path>] [--dry-run] [--day YYYY-MM-DD]\n"+
			"                      [--interval D] [--slice-bp N] [--keepback N]\n"+
			"       the hand-run sweep: the founder's preview with the books open,\n"+
			"       the day's feed run by hand, and the backfill of a missed day")
}

// sweepLogHandler serves GET /sweeps (#265) — the public sweep log:
// the intervals swept, the settings each ran under, the totals, and
// the members the assembly has exempted. The books stay open, every
// day; the assembly's monthly review reads this and the journal's
// "sweep" entries beside it.
func sweepLogHandler(led *ledger.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		logs, err := led.SweepLogs()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out, err := led.SweepOptOuts()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rows := make([]sweepLogJSON, 0, len(logs))
		for _, l := range logs {
			rows = append(rows, sweepLogJSON{
				Day: l.Day, TS: l.TS, Interval: l.Interval,
				SliceBP: l.SliceBP, KeepBack: l.KeepBack,
				Members: l.Members, Groats: l.Groats,
			})
		}
		if out == nil {
			out = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sweeps":   rows,
			"opt_outs": out,
		})
	})
}

// sweepLogJSON is the sweep log row's wire shape — the same words
// the ledger's log carries, tagged for the JSON reader.
type sweepLogJSON struct {
	Day      string `json:"day"`
	TS       string `json:"ts"`
	Interval string `json:"interval"`
	SliceBP  int64  `json:"slice_bp"`
	KeepBack int64  `json:"keep_back"`
	Members  int64  `json:"members"`
	Groats   int64  `json:"groats"`
}
