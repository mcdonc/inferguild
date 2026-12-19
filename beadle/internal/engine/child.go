package engine

import (
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// child is one spawned engine process (spawn mode): the model it
// serves and its restart bookkeeping. A goroutine per child runs
// the restart loop; the supervisor's probes read the child's port,
// never its struct — a down child shows up as a failed health
// probe, and this file's job is bringing the engine back.
type child struct {
	s    *Supervisor
	spec ModelSpec

	mu       sync.Mutex // guards cmd and failures
	cmd      *exec.Cmd
	failures int // consecutive quick exits; reset by StableUptime
}

// startChildren spawns one child per model and hands each its own
// restart loop.
func (s *Supervisor) startChildren(ctx context.Context) {
	for _, m := range s.cfg.Models {
		c := &child{s: s, spec: m}
		s.children = append(s.children, c)
		s.wg.Add(1)
		go c.run(ctx)
	}
}

// stopChildren kills every running child: Run's exit path. Kill, not
// Term — the engine is stateless (its state is the weights file),
// and a bounded shutdown beats a polite one that might not finish.
func (s *Supervisor) stopChildren() {
	for _, c := range s.children {
		c.kill()
	}
}

// kill stops the child's process, if it has one.
func (c *child) kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

// setCmd records the live process handle under the mutex.
func (c *child) setCmd(cmd *exec.Cmd) {
	c.mu.Lock()
	c.cmd = cmd
	c.mu.Unlock()
}

// run is the child's loop: spawn, wait for the exit, restart on the
// capped backoff. While the children are not wanted (a pause), the
// loop parks instead of restarting — Resume's unpark closes the
// wake channel and the spawn happens at once, with no crash backoff
// (a deliberate stop is not a failure). It returns when ctx is
// done — after stopChildren or the loop's own ctx checks have
// killed the process, so a beadle exit leaves no orphaned
// llama-server, and a pause kills only what it parked.
func (c *child) run(ctx context.Context) {
	defer c.s.wg.Done()
	for {
		artifact, ok := c.spawnArtifact(ctx)
		if !ok {
			return
		}
		cmd := exec.Command(
			c.s.cfg.Command[0],
			c.s.childArgs(c.spec, artifact)...)
		cmd.SysProcAttr = sysProcAttr()
		cmd.Stderr = &lineLog{log: c.s.log, model: c.spec.ID}
		if err := cmd.Start(); err != nil {
			c.s.log.Error("engine process failed to start",
				"model", c.spec.ID, "err", err)
			if !sleepCtx(ctx, c.noteExit()) {
				return
			}
			continue
		}
		c.setCmd(cmd) // before anything else: stopChildren must find it
		if ctx.Err() != nil || !c.s.childWanted() {
			// Cancellation or a pause raced the spawn — stopChildren
			// may have passed this child while cmd was still nil.
			// Kill it here; Wait reaps below, and the loop exits on
			// the ctx check or parks on the wanted check.
			_ = cmd.Process.Kill()
		}
		started := time.Now()
		err := cmd.Wait()
		c.setCmd(nil)
		if ctx.Err() != nil {
			return // shutdown killed it; nothing to restart
		}
		if !c.s.childWanted() {
			// The pause killed it (a parked loop's exit is expected,
			// not a failure: no backoff, no counter).
			if !c.s.awaitChildrenWanted(ctx) {
				return
			}
			continue
		}
		// A child that stayed up past StableUptime earned a reset:
		// its next failure is a fresh incident, not the tail of a
		// crash loop.
		if time.Since(started) >= c.s.cfg.StableUptime {
			c.resetFailures()
		}
		wait := c.noteExit()
		c.s.log.Warn("engine process exited; restarting",
			"model", c.spec.ID, "err", err, "backoff", wait)
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

// gatesClear blocks until every spawn gate is open — the park
// checks, in pause order: the member's park first (a pause outranks
// anything), then the verification gate (#43, §4): a child spawns
// only for a model the signed catalog vouches for —
// verify-before-load, literally: no verified manifest, no weights
// in VRAM, no process. Each wake re-reads both gates, so a catalog
// landing mid-run unparks the loop at once, and a pause during the
// wait parks it. False means the run is over (ctx ended).
func (c *child) gatesClear(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if !c.s.childWanted() {
			if !c.s.awaitChildrenWanted(ctx) {
				return false
			}
			continue // freshly unparked: re-read the gates
		}
		if _, _, _, ok := c.s.cfg.Verifier.Verified(c.spec.ID); !ok {
			if !c.s.awaitVerifiedFor(ctx, c.spec.ID) {
				return false
			}
			continue // freshly verified (or refused) — re-read the gates
		}
		return true
	}
}

// spawnArtifact blocks on the gates and returns the verified
// artifact with its gate's blessing — one read of the verifier
// authorizes the spawn and names the file, so there is no window
// between the check and the argv in which a revoked verification
// could leave the child loading the configured path blind. False
// means the run is over.
func (c *child) spawnArtifact(ctx context.Context) (artifact string, ok bool) {
	for {
		if !c.gatesClear(ctx) {
			return "", false
		}
		if _, artifact, _, ok := c.s.cfg.Verifier.Verified(c.spec.ID); ok {
			return artifact, true
		}
		// The gate opened and the artifact vanished between the two
		// verifier reads (a catalog pass revoked this model): re-park
		// and re-read, never spawn on a miss.
		if !c.s.awaitVerifiedFor(ctx, c.spec.ID) {
			return "", false
		}
	}
}

// awaitVerifiedFor parks one child's restart loop until its model
// verifies (a catalog arrived and moved the verified set) or ctx
// ends — the spawn-side half of verify-before-load (#43), shaped
// like awaitChildrenWanted. True means re-check the gates; false
// means the run is over. A wake that moved nothing (a refusal that
// left this model unverified) re-waits on the fresh generation
// instead of spinning.
func (s *Supervisor) awaitVerifiedFor(ctx context.Context, model string) bool {
	gen := s.cfg.Verifier.Generation()
	for {
		if !s.cfg.Verifier.Wait(ctx, gen) {
			return false
		}
		gen = s.cfg.Verifier.Generation()
		if _, _, _, ok := s.cfg.Verifier.Verified(model); ok {
			return true
		}
	}
}

// noteExit records one failed exit-or-start and returns the restart
// delay: failures consecutive failures at doubling from
// RestartMinBackoff, capped at RestartMaxBackoff — the dial's own
// schedule, applied to processes. A flapping child parks at the cap
// instead of storming the CPU.
func (c *child) noteExit() time.Duration {
	c.mu.Lock()
	c.failures++
	f := c.failures
	c.mu.Unlock()
	d := c.s.cfg.RestartMinBackoff
	for i := 1; i < f; i++ {
		d *= 2
		if d >= c.s.cfg.RestartMaxBackoff {
			return c.s.cfg.RestartMaxBackoff
		}
	}
	if d > c.s.cfg.RestartMaxBackoff {
		return c.s.cfg.RestartMaxBackoff
	}
	return d
}

// resetFailures clears the crash-loop counter.
func (c *child) resetFailures() {
	c.mu.Lock()
	c.failures = 0
	c.mu.Unlock()
}

// childArgs builds one model's engine command line: the configured
// leading arguments, the RAM-only silencing flags, and the model's
// own flags — llama-server's interface (-m, --port, --parallel), so
// the configured binary is invoked exactly as production invokes
// it. The -m path is artifact, the verified shard the spawn gate's
// own verifier read vouched for (#43) — never the configured path:
// a config path naming an unhashed file is exactly the
// unverified-local-file path §4 refuses.
func (s *Supervisor) childArgs(m ModelSpec, artifact string) []string {
	args := append([]string(nil), s.cfg.Command[1:]...)
	// RAM-only discipline (#23): the engine's own logging is off,
	// so nothing it prints can carry a member's traffic into the
	// beadle's log through the lineLog below.
	args = append(args, silencingArgs...)
	args = append(args, "-m", artifact)
	args = append(args, "--port", strconv.Itoa(m.Port))
	args = append(args, "--parallel", strconv.Itoa(m.Parallel))
	return append(args, m.Args...)
}

// silencingArgs are the launch flags every spawned engine carries,
// the argv half of the RAM-only discipline (#23). --log-disable is
// llama.cpp's own switch for its logging: startup, slot, and
// request logs — prompts included at verbose levels — all off, so
// the engine prints nothing that could carry a member's traffic.
// The stderr the engine still writes (a build that ignores the
// flag, a crash note) stays wired to the in-memory lineLog below:
// it lands in RAM and in the beadle's log, never on disk, and the
// engine's own complaint remains the member's real clue.
//
// The flags are chosen against llama.cpp's server options table
// (--log-disable). validate refuses the engine's known disk-writing
// switches (--log-file, --slot-save-path) wherever an operator might
// add them. The pinned-engine CI lane — the engine-builds item —
// re-verifies the choice against the artifact when that item lands;
// until then the mock engine is the build this is verified against,
// and a test pins the argv itself.
var silencingArgs = []string{"--log-disable"}

// lineLog forwards a child's stderr into the supervisor's log, one
// line per write: the engine's own complaint — a failed model load,
// a driver error — is the member's real clue when the node flips
// unhealthy. One lineLog per spawn; exec's copy goroutine is the
// only writer, and Wait retires it before the next spawn's writer
// exists. A line longer than maxLine flushes truncated rather than
// buffering without bound — a chatty engine must not grow the
// beadle's memory.
type lineLog struct {
	log   *slog.Logger
	model string
	buf   []byte
}

// maxLine bounds one forwarded stderr line.
const maxLine = 4 << 10

// Write implements io.Writer, flushing at newlines.
func (w *lineLog) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			if len(w.buf) > maxLine {
				// No newline in sight: emit truncated and reset, so a
				// chatty engine cannot grow the buffer without bound.
				w.emit(len(w.buf))
				w.buf = w.buf[:0]
			}
			return len(p), nil
		}
		w.emit(i)
		w.buf = w.buf[i+1:]
	}
}

// emit logs buf[:n] as one line, capped at maxLine.
func (w *lineLog) emit(n int) {
	if n > maxLine {
		n = maxLine
	}
	if line := strings.TrimSpace(string(w.buf[:n])); line != "" {
		w.log.Warn("engine stderr", "model", w.model, "line", line)
	}
}

// sleepCtx waits for d, reporting false if ctx ended it first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
