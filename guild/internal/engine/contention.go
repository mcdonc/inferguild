package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// The contention probe (issue #22): the portable detector of the
// member's own load. While the node serves, one single-token
// generation every ProbeInterval measures the time-to-first-token
// through the engine itself — no vendor API, which is why it works
// on every card (the portability claim is structural: the mock
// engine is the test, and it is an engine, not a driver). A
// collapse against the learned baseline is foreign load: the probe
// reports it (OnContention), the pause authority pauses, and this
// supervisor's Pause parks the children — VRAM freed. When probes
// recover (OnRecovery) and the machine has been idle for the
// cooldown (#268), the auto pause ends.
//
// Placement ("off the serving slots"): the probe asks one endpoint
// for one token only when a FRESH /slots read (taken at probe time,
// not the health probe's cached answer) shows a free slot — never a
// slot the guild's jobs hold. With every slot busy the tick is
// skipped: the node is serving, and its own queue's wait is not
// foreign load. The idle case — no engine serving at all — skips
// too: no engine, no probe, no GPU touched.
//
// Evidence rules, three of them:
//
//   - A probe that errors is health's domain, not contention's: no
//     verdict either way, and the baseline stands (an engine that
//     flaps must not make the next pace look like recovery). The
//     next successful probe is a warm-up — it carries no verdict and
//     leaves no trace — because it measures a restarted engine's
//     cold start, not load.
//   - A probe that times out is the deepest collapse: a generation
//     that cannot finish within ProbeTimeout is heavier than any
//     N× a baseline could express, so it takes the collapse verdict
//     (but never folds into the baseline — it would poison the
//     median). Missing this would make the heaviest foreign load
//     the least detectable.
//   - After a lifetime boundary — a pause, an unpark, a re-park
//     (the supervisor's probeEpoch) — the first successful probe is
//     also a warm-up: a freshly reloaded engine's first generation
//     is warm-up cost, not evidence about load. Without this, a
//     reload's cold first token would be judged as foreign load and
//     the auto pause could never auto-resume.
//
// While an AUTO pause holds, the probe keeps measuring — the
// engine is not ours to stop, so something still serves: the
// member's other work, the engine's other clients. K clean probes
// resume, and the hold on re-entry (#268) gates the report: the
// recovery fires only once the machine has been idle for
// PauseCooldown. The idle clock starts at the first clean verdict
// after busy evidence and any busy evidence — a collapse verdict,
// a tick that finds the slots busy — zeroes it, so every take-back
// of the GPU restarts the clock. The cooldown costs the owner
// nothing — the GPU was in use anyway. It only stops the node from
// re-promising capacity it will immediately withdraw again. The
// clock's era boundaries are enforced where the eras are: Pause and
// Resume zero it, so every pause era starts and ends spent, and the
// report spends it on firing — one report per era, never a stale
// clock's echo. A MANUAL pause parks the probe itself: stickiness —
// no reading lifts what the member set by hand.
//
// The probe rides the Run loop's probe ticker, one attempt at a
// time (probeMu's TryLock coalesces overlaps — a probe wedged on
// its timeout does not pile up behind itself).

// probeTokens and probePrompt are the probe's scale: one token, the
// self-benchmark's request shape at minimum size (#16's machinery,
// reused). The reply's content does not matter; the clock does.
const probeTokens = 1
const probePrompt = "."

// ttftWindow is how many clean probes a baseline keeps, and
// ttftLearn is how many it needs before it judges: a collapse
// verdict against a one-sample "baseline" would be noise wearing a
// verdict's clothes.
const ttftWindow = 8
const ttftLearn = 3

// ttft is one model id's learned time-to-first-token at its
// endpoint: the windowed median of clean probes, plus the warm-up
// bookkeeping. Keyed per id, not per endpoint (#81): ids sharing a
// URL learn separately — a swap-heavy sibling's samples must not
// move the baseline another id is judged against, and a pooled
// median would both mask real load on a fast id and manufacture
// collapse on a slow one. Guarded by the supervisor's probeMu.
type ttft struct {
	samples []time.Duration
	// warmup: the next successful probe carries no verdict (see
	// probeMeasure). warmupTimeouts counts consecutive warm-up probes
	// that timed out — one is a cold start, two is load.
	warmup         bool
	warmupTimeouts int
	// lastElapsed carries a collapse verdict's elapsed time to the
	// report's reason string (probeMeasure → reportCollapse).
	lastElapsed time.Duration
}

// sample folds one clean probe into the window.
func (b *ttft) sample(d time.Duration) {
	b.samples = append(b.samples, d)
	if len(b.samples) > ttftWindow {
		b.samples = b.samples[len(b.samples)-ttftWindow:]
	}
}

// ready reports whether the baseline has enough samples to judge.
func (b *ttft) ready() bool { return len(b.samples) >= ttftLearn }

// median is the baseline's value — the middle sample, robust to a
// single slow outlier (a GC pause, a scheduler hiccup).
func (b *ttft) median() time.Duration {
	if len(b.samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), b.samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[len(sorted)/2]
}

// probeContention is one probe tick: pick a target, take a fresh
// slot reading, measure, and report by state. See the file comment
// for the evidence rules.
func (s *Supervisor) probeContention(ctx context.Context) {
	if s.cfg.OnContention == nil && s.cfg.OnRecovery == nil {
		return // unwired: no authority to decide, no GPU to touch
	}
	if !s.probeMu.TryLock() {
		return // the previous probe is still measuring; skip the tick
	}
	defer s.probeMu.Unlock()

	s.syncProbeEpoch()
	paused, auto := s.pausedState()
	if paused && !auto {
		return // manual pause: the probe parks (stickiness)
	}
	baseURL, model, ok := s.probeTarget()
	if !ok {
		// Nothing serving to probe through: the engine is gone or
		// every slot is busy. Either way the quiet claim is unearned
		// (#268): the cooldown clock does not run.
		s.markBusy()
		return
	}
	// The fresh slot read is the placement rule's teeth: the health
	// probe's cached count can be a full interval stale, and a guild
	// job that took the last slot in that window must not turn the
	// probe's own queue wait into "foreign load".
	free, err := s.freeSlots(ctx, baseURL)
	if err != nil {
		// The read failed: health's domain, no evidence either way
		// (#22). The cooldown clock keeps running through an error
		// window — a recovery landing after a long one judges a
		// pace it has not seen. Accepted: errors are not busy
		// evidence, and driver-sourced triggers are the phase-1 fix.
		return
	}
	if free < 1 {
		s.markBusy() // slots busy: the machine is generating (#268)
		return       // off the serving slots, skip the tick
	}
	b := s.baselineFor(baseURL, model.ID)
	switch s.probeMeasure(ctx, b, baseURL, model) {
	case verdictCollapse:
		s.reportCollapse(model, b, b.lastElapsed)
	case verdictClean:
		if paused {
			s.reportClean()
		}
	}
}

// probeVerdict is one probe's outcome, after the evidence rules.
type probeVerdict int

const (
	// verdictNone: not evidence — the run is ending, the engine
	// errored (health's domain), the probe was a warm-up, or a
	// timeout landed before the baseline could judge.
	verdictNone probeVerdict = iota
	// verdictClean: the probe folded into the baseline.
	verdictClean
	// verdictCollapse: the probe is foreign load.
	verdictCollapse
)

// probeMeasure runs one probe and applies the evidence rules (the
// file comment's three): engine errors park the verdict and keep
// the baseline, timeouts are the deepest collapse, warm-ups carry
// no verdict and leave no trace. The elapsed time of a collapse
// verdict is left in b.lastElapsed for the report's reason string.
// probeMu-held.
func (s *Supervisor) probeMeasure(
	ctx context.Context,
	b *ttft,
	baseURL string,
	m ModelSpec,
) probeVerdict {
	elapsed, err := s.probeModel(ctx, baseURL, m)
	timedOut := false
	if err != nil {
		if ctx.Err() != nil {
			return verdictNone // the run is ending; not evidence
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			b.warmup = true // an engine error makes the next success a cold re-warm
			return verdictNone
		}
		timedOut = true
		elapsed = s.cfg.ProbeTimeout // the deepest collapse a probe can report
	}
	if b.warmup {
		// A warm-up probe carries no verdict and leaves no trace: it
		// measures a freshly reloaded engine's cold start, which is
		// unrepresentative by definition — folding it would let one
		// cold (or flap-recovering) sample poison the median the
		// verdicts judge against. A warm-up that succeeds clears the
		// flag; one that times out is retried — but only once. A
		// second consecutive timeout is judged as the collapse it is:
		// under timeout-level load the pause must not flap open.
		if timedOut {
			b.warmupTimeouts++
			if b.warmupTimeouts > 1 {
				b.warmup = false // fall through: judged below
			} else {
				return verdictNone
			}
		} else {
			b.warmup = false
			b.warmupTimeouts = 0
			return verdictNone
		}
	}
	if timedOut || s.collapsed(b, elapsed) {
		// Not ready: a timeout during learning is not a verdict. A
		// collapsed or timed-out probe never folds into the baseline.
		if !b.ready() {
			return verdictNone
		}
		b.warmupTimeouts = 0
		b.lastElapsed = elapsed
		return verdictCollapse
	}
	b.sample(elapsed)
	return verdictClean
}

// syncProbeEpoch carries the supervisor's lifetime boundaries into
// the baselines: when the epoch moved (pause, unpark, re-park),
// every baseline re-warms — its next sample measures a freshly
// (re)loaded engine — and the recovery streak starts over, so one
// cycle's streak cannot shorten the next. probeMu-held.
func (s *Supervisor) syncProbeEpoch() {
	ep := s.probeEpochNow()
	if s.probeSeen == ep {
		return
	}
	s.probeSeen = ep
	s.recoverRun = 0
	for _, b := range s.ttft {
		b.warmup = true
		// the one-absorbed-timeout allowance is per warm-up period
		b.warmupTimeouts = 0
	}
}

// reportCollapse is one collapsed (or timed-out) probe's verdict:
// it reports contention (the authority pauses). A collapsed probe
// never folds into the baseline. The busy evidence also zeroes the
// cooldown clock (#268): the machine is generating, and the quiet
// streak that re-advertises the node starts over. (An auto pause
// already holding is not re-paused — the authority refuses — so
// this is the only zeroing a mid-era collapse gets.)
// probeMu-held.
func (s *Supervisor) reportCollapse(
	model ModelSpec,
	b *ttft,
	elapsed time.Duration,
) {
	s.recoverRun = 0
	s.markBusy()
	if s.cfg.OnContention != nil {
		s.cfg.OnContention(fmt.Sprintf(
			"%s: time-to-first-token %s vs %s baseline (%.1fx)",
			model.ID,
			elapsed.Round(time.Millisecond),
			b.median().Round(time.Millisecond),
			s.cfg.ProbeCollapse,
		))
	}
}

// reportClean is one clean probe while auto-paused: the Kth clean
// verdict of the streak reports recovery (the authority resumes) —
// unless the cooldown still runs (#268). The streak counts clean
// verdicts and breaks only on busy evidence or an era boundary, so
// its members need not be consecutive probes. The first clean
// verdict after busy evidence starts the idle clock; the report
// waits until the clock is PauseCooldown old. A streak that
// completed early holds: the node does not re-advertise capacity
// the member may withdraw again within the cooldown. The clock is
// spent on firing, so one pause era yields one report and a stale
// clock can never echo into the next. probeMu-held; recoverRun is
// the caller's probeMu-exclusive field and is bumped before the
// section below, race-free under probeMu. The clock lives under mu
// (the pause state's own mutex — Pause and Resume zero it at the
// era's edges), so the clock and the fire decision share one mu
// section, and the report fires outside every lock.
func (s *Supervisor) reportClean() {
	now := time.Now()
	s.recoverRun++
	s.mu.Lock()
	if s.idleSince.IsZero() {
		s.idleSince = now // quiet at last: the cooldown clock starts
	}
	fire := s.recoverRun >= s.cfg.ProbeRecoverCount &&
		s.cfg.OnRecovery != nil &&
		!now.Before(s.idleSince.Add(s.cfg.PauseCooldown))
	if fire {
		s.recoverRun = 0
		s.idleSince = time.Time{} // one report per pause era: the clock is spent
	}
	s.mu.Unlock()
	if fire {
		s.cfg.OnRecovery()
	}
}

// markBusy zeroes the cooldown clock (#268): the machine is
// generating — a collapse verdict, a slot-busy tick — and the quiet
// streak that re-advertises the node starts over. Callers hold
// probeMu; mu is taken inside, and the probeMu → mu order is the
// house's (probeTarget, and the report → authority → Pause chain,
// already run it).
func (s *Supervisor) markBusy() {
	s.mu.Lock()
	s.idleSince = time.Time{}
	s.mu.Unlock()
}

// collapsed judges one elapsed probe against a ready baseline: N×
// the median AND past the absolute floor — a floorless rule would
// let a 300µs baseline call 1.2ms foreign load.
func (s *Supervisor) collapsed(b *ttft, elapsed time.Duration) bool {
	if !b.ready() {
		return false // still learning: no verdict, no trigger
	}
	return elapsed >= time.Duration(s.cfg.ProbeCollapse*float64(b.median())) &&
		elapsed >= s.cfg.ProbeFloor
}

// probeTarget picks the next endpoint to measure: one with a live
// model in the last health probe, round-robin so a multi-model node
// spreads the load across its ids as well as its URLs (#81). (The
// free-slot half of the placement rule is checked fresh at probe
// time — see probeContention.) No target — idle — is ok=false.
func (s *Supervisor) probeTarget() (baseURL string, model ModelSpec, ok bool) {
	s.mu.Lock()
	slots := make(map[string]bool, len(s.models))
	for _, m := range s.models {
		slots[m.ID] = m.SlotsFree > 0
	}
	type target struct {
		url   string
		model ModelSpec
	}
	var candidates []target
	allowed := make(map[ttftKey]bool, len(s.endpoints)*2)
	for _, ep := range s.endpoints {
		for _, m := range ep.models {
			// The slot map is the advertisement's verified models
			// (verifiedSlots wrote it), so a qualifying id is one the
			// catalog vouches for — the probe generates against it and
			// the #43 gate holds here too. Grouped endpoints (#81)
			// carry several ids per URL; each qualifying id is its own
			// candidate, so the round-robin spreads within the group
			// as well as across endpoints.
			if slots[m.ID] {
				candidates = append(
					candidates,
					target{url: ep.baseURL, model: m},
				)
				// The baseline set mirrors the live, verified serving
				// set: an id that lost verification or left the config
				// has its samples pruned below, so a re-verified return
				// is re-learned, not judged on stale history.
				allowed[ttftKey{ep.baseURL, m.ID}] = true
			}
		}
	}
	// While paused the learned baselines stay: the prune runs only
	// while serving, so an auto-paused window's cleans keep their
	// history and the recovery verdict judges against the same
	// baseline the collapse did. An id lost while paused goes at the
	// first serving tick.
	if !s.paused {
		for k := range s.ttft {
			if !allowed[k] {
				delete(s.ttft, k)
			}
		}
	}
	s.mu.Unlock()
	if len(candidates) == 0 {
		return "", ModelSpec{}, false
	}
	t := candidates[s.probeIdx%len(candidates)]
	s.probeIdx++
	return t.url, t.model, true
}

// freeSlots takes one endpoint's current free-slot count — the
// probe-time read the placement rule needs fresh (the health
// probe's cached answer can be an interval old). A read that fails
// returns -1: the caller skips, judging nothing. (Consequence,
// accepted: an engine whose /slots breaks while generation still
// works silences the probe — no verdict either way until /slots
// answers again.)
func (s *Supervisor) freeSlots(
	ctx context.Context,
	baseURL string,
) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	var slots []struct {
		IsProcessing bool `json:"is_processing"`
	}
	if err := s.getJSON(
		ctx,
		http.MethodGet,
		baseURL+"/slots",
		&slots,
	); err != nil {
		return -1, err
	}
	free := 0
	for _, sl := range slots {
		if !sl.IsProcessing {
			free++
		}
	}
	return free, nil
}

// ttftKey is a baseline's address: the endpoint URL plus the model
// id. Ids are unique config-wide, so the URL half is redundant for
// lookup — it keeps the map's namespace honest (an id's history
// belongs to the engine process serving it).
type ttftKey struct {
	url string
	id  string
}

// baselineFor returns the model id's baseline at its endpoint,
// creating it on first use. probeMu-held.
func (s *Supervisor) baselineFor(baseURL, modelID string) *ttft {
	k := ttftKey{url: baseURL, id: modelID}
	b, ok := s.ttft[k]
	if !ok {
		b = &ttft{}
		s.ttft[k] = b
	}
	return b
}

// probeModel measures one model's time-to-first-token at probe
// scale: a non-streaming one-token completion, timed wall-clock —
// benchmarkModel's shape (the response arrives whole with an exact
// usage count; the clock is time.Now, because a probe measures real
// time or it measures nothing), at the benchmark's minimum size.
func (s *Supervisor) probeModel(
	ctx context.Context,
	baseURL string,
	m ModelSpec,
) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.ProbeTimeout)
	defer cancel()

	body, err := json.Marshal(map[string]any{
		"model": m.ID,
		"messages": []map[string]string{
			{"role": "user", "content": probePrompt},
		},
		"max_tokens": probeTokens,
		"stream":     false,
	})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("probe request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("probe status %s", resp.Status)
	}
	var out struct {
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("probe response: %w", err)
	}
	if out.Usage.CompletionTokens < 1 {
		return 0, fmt.Errorf(
			"engine reported %d completion tokens",
			out.Usage.CompletionTokens,
		)
	}
	return time.Since(start), nil
}
