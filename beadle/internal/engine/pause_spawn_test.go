package engine_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/protocol"
)

// pauseSpawnConfig is spawnConfig with the contention probe's test
// timings (probe ticks in milliseconds, reload attempts shortly
// behind them) and a mutate hook for the probe wiring.
func pauseSpawnConfig(
	model engine.ModelSpec,
	mutate func(*engine.Config),
) engine.Config {
	cfg := spawnConfig(model)
	cfg.ProbeInterval = 15 * time.Millisecond
	cfg.ProbeFloor = time.Millisecond
	cfg.ProbeRecoverCount = 2
	cfg.RequestTimeout = 2 * time.Second
	cfg.ProbeTimeout = 2 * time.Second
	cfg.ReloadInterval = 120 * time.Millisecond
	if mutate != nil {
		mutate(&cfg)
	}
	return cfg
}

// writePace sets the child's token-delay injection.
func writePace(t *testing.T, paceFile string, d time.Duration) {
	t.Helper()
	if err := os.WriteFile(paceFile, []byte(d.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSpawnModePauseFreesVRAM is the manual-pause acceptance in
// spawn mode: pause stops the child (no llama-server left — the
// process is dead and stays dead across the restart backoff
// window, because the loop parks), the advertisement drops the
// models and says paused, and resume reloads the static model list
// and re-proves it — active again.
func TestSpawnModePauseFreesVRAM(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	pidfile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("ENGINE_CHILD_PIDFILE", pidfile)

	model := childModel(t, freePort(t))
	s := engine.New(spawnConfig(model))
	stop := runSupervisor(t, s)

	poll(
		t,
		"active with the spawned child serving",
		3*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	pid := childPID(t, pidfile)
	if !alive(pid) {
		t.Fatalf("child pid %d is not running", pid)
	}

	s.Pause("beadle pause requested", false)
	poll(t, "paused advertised", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStatePaused)
	})
	poll(t, "child stopped", 2*time.Second, func() bool { return !alive(pid) })
	if c := s.Capacity(); len(c.Models) != 0 {
		t.Fatalf("paused spawn-mode ad kept models: %+v", c.Models)
	}
	// The parked loop must not respawn: wait out the restart
	// backoff window and re-check. A respawning child would also
	// rewrite the pidfile, so both the pid and the file are watched.
	stamped := statModTime(t, pidfile)
	time.Sleep(200 * time.Millisecond) // far past RestartMaxBackoff
	if alive(pid) {
		t.Fatal("child respawned while paused — the park gate failed")
	}
	if got := statModTime(t, pidfile); !got.Equal(stamped) {
		t.Fatal(
			"pidfile rewritten while paused — a child respawned and died again",
		)
	}

	s.Resume()
	poll(
		t,
		"active after resume (model reloaded and re-proven)",
		5*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	if c := s.Capacity(); len(c.Models) != 1 {
		t.Fatalf("models after resume: %+v, want the reloaded model", c.Models)
	}
	pid2 := childPID(t, pidfile)
	if !alive(pid2) {
		t.Fatalf("reloaded child pid %d is not running", pid2)
	}
	stop()
}

// TestSpawnModeAutoPauseCycle pins the auto-pause lifecycle in
// spawn mode, end to end, with the TTFT injected through the child's
// pace file: collapse → auto-pause (children parked, VRAM freed) →
// reload attempts that still collapse get parked again, the pause
// holding → the pace recovering ends the pause (the attempt stays
// up) → active again. The whole cycle runs in well under a second.
func TestSpawnModeAutoPauseCycle(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	paceFile := filepath.Join(dir, "pace")
	t.Setenv("ENGINE_CHILD_PIDFILE", pidfile)
	t.Setenv("ENGINE_CHILD_PACE", paceFile)
	writePace(t, paceFile, time.Millisecond)

	model := childModel(t, freePort(t))
	var mu sync.Mutex
	contentions, recoveries := 0, 0
	var s *engine.Supervisor
	s = engine.New(pauseSpawnConfig(model, func(c *engine.Config) {
		c.OnContention = func(reason string) {
			mu.Lock()
			contentions++
			mu.Unlock()
			s.Pause(reason, true) // the authority's effect, as main wires it
		}
		c.OnRecovery = func() {
			mu.Lock()
			recoveries++
			mu.Unlock()
			s.Resume() // the same wiring's other half
		}
	}))
	stop := runSupervisor(t, s)
	defer stop()

	poll(
		t,
		"active with the spawned child serving",
		3*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	pid := childPID(t, pidfile)
	if !alive(pid) {
		t.Fatalf("child pid %d is not running", pid)
	}

	// Foreign load: the pace collapses. The baseline was learned at
	// the fast pace; the probe reports contention and the wiring
	// pauses — the child parks and the state says paused.
	writePace(t, paceFile, 400*time.Millisecond)
	poll(t, "contention reported and auto-paused", 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return contentions >= 1 && stateIs(s, protocol.NodeStatePaused)
	})
	poll(
		t,
		"child parked (VRAM freed)",
		2*time.Second,
		func() bool { return !alive(pid) },
	)

	// Reload attempts while the load stays: the child comes up, the
	// probe collapses on it, the attempt parks. The pause holds —
	// no recovery, the state never leaves paused — and the pidfile
	// shows the attempts happened. (Under the race detector the
	// re-exec'd child is itself a race binary, so the budgets are
	// seconds, not the mechanism's milliseconds.)
	attemptsBefore := statModTime(t, pidfile)
	poll(t, "a reload attempt happened", 5*time.Second, func() bool {
		return !statModTime(t, pidfile).Equal(attemptsBefore)
	})
	time.Sleep(300 * time.Millisecond) // at least one full attempt cycle
	mu.Lock()
	c, r := contentions, recoveries
	mu.Unlock()
	if r != 0 {
		t.Fatalf("recovery reported while the load stayed: %d", r)
	}
	if !stateIs(s, protocol.NodeStatePaused) {
		t.Fatal("state left paused while the load stayed")
	}
	if c < 1 {
		t.Fatalf("no contention report across the attempts: %d", c)
	}
	// The re-park is real: with the load still on, a parked window
	// exists in which the CURRENT attempt's child is dead — the
	// "VRAM freed again after a re-collapsed attempt" half that the
	// mtime check alone cannot see (a broken re-park leaves children
	// running and still passes everything above).
	poll(t, "re-parked attempt's child dead", 3*time.Second, func() bool {
		return !alive(childPID(t, pidfile))
	})

	// The coast clears: the next attempt's probes are clean, the
	// recovery report fires, the wiring resumes, and the node
	// re-proves itself active.
	writePace(t, paceFile, time.Millisecond)
	poll(t, "recovery reported and resumed", 6*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return recoveries >= 1
	})
	poll(t, "active again after recovery", 8*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	pid2 := childPID(t, pidfile)
	if !alive(pid2) {
		t.Fatalf("recovered child pid %d is not running", pid2)
	}
}

// childPID reads the child's pid from the pidfile the child role
// writes on spawn.
func childPID(t *testing.T, pidfile string) int {
	t.Helper()
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("read pidfile: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse pidfile %q: %v", b, err)
	}
	return pid
}

// statModTime reports the pidfile's mtime — the parked-loop watch:
// a respawn rewrites it.
func statModTime(t *testing.T, path string) time.Time {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.ModTime()
}

// TestSpawnModeManualUpgradeParksAttempt pins the upgrade path's
// spawn-mode half, which the URL-mode upgrade test cannot reach: a
// manual pause landing while an auto pause's reload attempt has its
// children UP must kill them — the member's command frees the VRAM
// the attempt holds, the kind moves (the probe parks), and the
// advertisement drops the attempt's models. OnRecovery is wired to
// a recorder only (no resume), so the attempt stays up determin-
// istically until the member's pause lands on it.
func TestSpawnModeManualUpgradeParksAttempt(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	paceFile := filepath.Join(dir, "pace")
	t.Setenv("ENGINE_CHILD_PIDFILE", pidfile)
	t.Setenv("ENGINE_CHILD_PACE", paceFile)
	writePace(t, paceFile, time.Millisecond)

	model := childModel(t, freePort(t))
	var mu sync.Mutex
	contentions, recoveries := 0, 0
	var s *engine.Supervisor
	s = engine.New(pauseSpawnConfig(model, func(c *engine.Config) {
		c.OnContention = func(reason string) {
			mu.Lock()
			contentions++
			mu.Unlock()
			s.Pause(reason, true)
		}
		c.OnRecovery = func() { // recorder only: the attempt stays up
			mu.Lock()
			recoveries++
			mu.Unlock()
		}
	}))
	stop := runSupervisor(t, s)
	defer stop()

	poll(
		t,
		"active with the spawned child serving",
		3*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	writePace(t, paceFile, 400*time.Millisecond)
	poll(t, "auto-paused, child parked", 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return contentions >= 1 && stateIs(s, protocol.NodeStatePaused)
	})

	// The coast clears: a reload attempt comes up, its probes are
	// clean (recovery reported — recorded, not acted on), and the
	// attempt's child STAYS UP. That is the state the member's
	// pause must land on.
	writePace(t, paceFile, time.Millisecond)
	poll(t, "reload attempt up and clean (recovery reported, not acted on)",
		5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return recoveries >= 1 && alive(childPID(t, pidfile))
		})

	// The member's command, on top of the probe pause with the
	// attempt's children up.
	s.Pause("beadle pause requested", false)
	poll(t, "upgrade parks the attempt's child", 2*time.Second, func() bool {
		return !alive(childPID(t, pidfile))
	})
	if c := s.Capacity(); len(c.Models) != 0 {
		t.Fatalf("upgraded ad kept the attempt's models: %+v", c.Models)
	}
	if !stateIs(s, protocol.NodeStatePaused) {
		t.Fatal("upgrade did not hold the pause")
	}
	mu.Lock()
	r := recoveries
	mu.Unlock()
	if r == 0 {
		t.Fatal("precondition failed: no recovery preceded the upgrade")
	}
}
