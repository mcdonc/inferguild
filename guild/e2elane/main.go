// Command e2elane is the engine lane's behavior suite (issue #57):
// the pinned llama-server, launched by the lane itself and metered
// by the real engine supervisor in attach mode (#110), driven
// through the checks a mock cannot lie about —
// chat-template rendering against golden outputs, slot reporting,
// reasoning-marker handling, prefill timing — plus a negative
// control: the same suite run against a deliberately broken engine
// stand-in, where every check must fail, proving the lane detects
// the breakage it exists to catch.
//
// The lane lives under daemon/ on purpose: it composes the
// supervisor and the verifier (daemon/internal/*), which only a
// daemon-rooted package may import — the same composition rule
// daemon's e2e tests follow.
//
// Modes:
//
//   - real (default): run the pinned engine and attach
//     engine.Supervisor to it twice — phase A with the model's own chat
//     template (template golden, completion golden, slots, prefill
//     timing) and phase B with a think-declaring template plus
//     --reasoning-format deepseek (reasoning-marker extraction,
//     forced by a GBNF grammar so the output is deterministic).
//     Every number the suite pins — seeds, temperatures, threads —
//     is a constant here; the only model-dependent outputs are the
//     golden files under engines/lane/golden, checked in.
//
//   - selftest (--selftest): no engine needed. The suite runs
//     against an in-process broken stand-in (green /health, broken
//     behavior) and every check must fail; a supervisor pointed at
//     the stand-in must never advertise active, and one pointed at
//     a dead /health must stay inactive too. Any check that passes
//     against the broken stand-in means the lane's detection is
//     broken — the lane fails itself.
//
// CI wiring: the selftest runs in CI; the real lane runs wherever a
// maker points --llama-server at a local llama.cpp build — the lane
// is the engine's operator, and CI distributes no engines (#110).
package main

import (
	"context"
	"encoding/json"
	"flag"

	"fmt"
	"github.com/mcdonc/inferguild/internal/usage"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Defaults for the pinned run. Threads are pinned because greedy
// decoding must not depend on the host's core count; two is also
// what CI's runner can sustain alongside the rest of the job.
const (
	defaultThreads  = 2
	defaultParallel = 2
	defaultCtx      = 2048
	defaultGolden   = "engines/lane/golden"
	defaultOut      = "lane-out"

	// waitActiveTimeout bounds one supervisor phase: model load,
	// health probe, and the 50-token self-benchmark on the pinned
	// smoke model measure seconds on a runner; two minutes leaves
	// an order of magnitude for a cold cache.
	waitActiveTimeout = 2 * time.Minute
)

// laneConfig is the parsed command line.
type laneConfig struct {
	selftest    bool
	writeGolden bool
	llamaBin    string
	model       string
	modelID     string
	goldenDir   string
	outDir      string
	identity    string
	threads     int
	parallel    int
	ctx         int
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(os.Args[1:], log); err != nil {
		log.Error("engine-lane", "err", err)
		os.Exit(1)
	}
}

func run(args []string, log *slog.Logger) error {
	cfg := &laneConfig{}
	flag.BoolVar(
		&cfg.selftest,
		"selftest",
		false,
		"negative control: the suite must fail against a deliberately broken engine",
	)
	flag.BoolVar(
		&cfg.writeGolden,
		"write-golden",
		false,
		"write the golden files instead of comparing (re-pin after a deliberate "+
			"engine move)",
	)
	flag.StringVar(
		&cfg.llamaBin,
		"llama-server",
		"",
		"path to the pinned llama-server (real mode, required)",
	)
	flag.StringVar(
		&cfg.model,
		"model",
		"",
		"path to the pinned smoke model GGUF (real mode, required)",
	)
	flag.StringVar(
		&cfg.modelID,
		"model-id",
		"stories260K",
		"catalog model id the lane serves",
	)
	flag.StringVar(
		&cfg.goldenDir,
		"golden",
		defaultGolden,
		"directory holding the golden files",
	)
	flag.StringVar(
		&cfg.outDir,
		"out",
		defaultOut,
		"directory for the lane report and timing artifact",
	)
	flag.StringVar(
		&cfg.identity,
		"identity",
		"llama.cpp",
		"the engine identity the attached supervisor advertises",
	)
	flag.IntVar(
		&cfg.threads,
		"threads",
		defaultThreads,
		"llama-server --threads (pinned: greedy decode must not depend on core "+
			"count)",
	)
	flag.IntVar(
		&cfg.parallel,
		"parallel",
		defaultParallel,
		"llama-server --parallel slots",
	)
	flag.IntVar(&cfg.ctx, "ctx", defaultCtx, "llama-server --ctx-size")
	usage.SetCommandLine("guild e2elane [--flags]")
	flag.Parse()

	if cfg.selftest {
		return runSelftest(log)
	}
	return runReal(cfg, log)
}

// runReal drives the pinned engine through the behavior suite.
func runReal(cfg *laneConfig, log *slog.Logger) error {
	if cfg.llamaBin == "" || cfg.model == "" {
		return fmt.Errorf("real mode needs --llama-server and --model")
	}
	for _, p := range []string{cfg.llamaBin, cfg.model} {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	gold, err := loadGoldens(cfg.goldenDir, cfg.writeGolden)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.outDir, 0o755); err != nil {
		return err
	}

	// The trust path is real too: a fresh guild key, a signed catalog
	// naming the smoke model's true digest, and the verifier the
	// supervisor gates every spawn on — no lane shortcuts into an
	// unverified load.
	g, err := mintGuild(cfg.identity, cfg.modelID, cfg.model)
	if err != nil {
		return err
	}
	defer g.close()

	report := newReport(cfg.identity, cfg.modelID)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	log.Info("phase A: the model's own template", "identity", g.identity)
	supA, err := g.supervisePhaseA(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer supA.stop()
	if err := waitActive(supA.sup, waitActiveTimeout); err != nil {
		return fmt.Errorf("phase A never went active: %w", err)
	}
	baseA := fmt.Sprintf("http://127.0.0.1:%d", supA.port)
	phaseAChecks(ctx, baseA, cfg, gold, report, log)
	if err := gold.put(log); err != nil {
		return err
	}

	log.Info("phase B: reasoning extraction under the think template")
	supB, err := g.supervisePhaseB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer supB.stop()
	if err := waitActive(supB.sup, waitActiveTimeout); err != nil {
		return fmt.Errorf("phase B never went active: %w", err)
	}
	baseB := fmt.Sprintf("http://127.0.0.1:%d", supB.port)
	phaseBChecks(ctx, baseB, report, log)

	return finish(report, cfg.outDir, gold, log)
}

// check is one behavior the suite pins. name is the report key and
// the log prefix; run does the work and returns the reason it failed.
type check struct {
	name string
	run  func() error
}

// phaseAChecks runs phase A's suite against the spawned child and
// records every result. A check failure is recorded, not fatal — the
// lane wants the whole suite's verdict in one report — but finish
// fails the lane if any check failed.
func phaseAChecks(
	ctx context.Context,
	base string,
	cfg *laneConfig,
	gold *goldens,
	report *report,
	log *slog.Logger,
) {
	var timings *engineTimings
	runs := []check{
		{"health", func() error { return checkHealth(ctx, base) }},
		{"slots", func() error { return checkSlots(ctx, base, cfg.parallel) }},
		{"template", func() error { return checkTemplate(ctx, base, gold) }},
		{
			"completion",
			func() error { return checkCompletion(ctx, base, gold) },
		},
		{
			"completion-stream",
			func() error { return checkCompletionStream(ctx, base, gold) },
		},
		{"prefill", func() error {
			var err error
			timings, err = checkPrefill(ctx, base)
			return err
		}},
	}
	runChecks(report, log, runs)
	if timings != nil {
		report.Timings = timings
	}
}

// phaseBChecks runs the reasoning-marker extraction suite.
func phaseBChecks(
	ctx context.Context,
	base string,
	report *report,
	log *slog.Logger,
) {
	runs := []check{
		{"reasoning", func() error { return checkReasoning(ctx, base) }},
		{
			"reasoning-stream",
			func() error { return checkReasoningStream(ctx, base) },
		},
	}
	runChecks(report, log, runs)
}

// runChecks executes the suite, logging and recording each verdict.
func runChecks(report *report, log *slog.Logger, runs []check) {
	for _, c := range runs {
		err := c.run()
		report.add(c.name, err)
		if err != nil {
			log.Error("check failed", "check", c.name, "err", err)
			continue
		}
		log.Info("check passed", "check", c.name)
	}
}

// finish writes the report artifact and fails the lane on any failed
// check or missing golden.
func finish(
	report *report,
	outDir string,
	gold *goldens,
	log *slog.Logger,
) error {
	path := filepath.Join(outDir, "lane-report.json")
	b, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if err := gold.err(); err != nil {
		return err
	}
	if len(report.failed()) > 0 {
		return fmt.Errorf(
			"%d/%d checks failed (report: %s)",
			len(report.failed()),
			report.total,
			path,
		)
	}
	log.Info(
		"engine-lane: all checks passed",
		"total",
		report.total,
		"report",
		path,
	)
	return nil
}

// report is the lane's verdict artifact: one row per check, plus the
// recorded prefill timings. It is the CI artifact a flaky or drifted
// lane is diagnosed from.
type report struct {
	Identity string         `json:"identity"`
	Model    string         `json:"model"`
	Checks   []checkResult  `json:"checks"`
	Timings  *engineTimings `json:"timings,omitempty"`
	total    int
}

// checkResult is one check's row.
type checkResult struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Err  string `json:"error,omitempty"`
}

func newReport(identity, model string) *report {
	return &report{Identity: identity, Model: model}
}

// add records one verdict.
func (r *report) add(name string, err error) {
	r.Checks = append(
		r.Checks,
		checkResult{Name: name, OK: err == nil, Err: errorText(err)},
	)
	r.total++
}

// failed names the checks that did not pass, in run order.
func (r *report) failed() []string {
	var out []string
	for _, c := range r.Checks {
		if !c.OK {
			out = append(out, c.Name)
		}
	}
	return out
}

// errorText flattens a nil-safe error message.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
