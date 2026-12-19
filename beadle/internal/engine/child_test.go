package engine_test

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

// TestEngineChildProcess is two roles in one function. With
// ENGINE_CHILD unset it is an ordinary (skipped) test. When the
// spawn-mode tests exec this very test binary — Command =
// childCommand() — the testing framework stops flag parsing at
// "--", the supervisor's appended model flags arrive in
// flag.Args(), and this body serves the mock engine on the given
// port until the supervisor kills it: the os/exec helper pattern,
// with the mock engine as the helper. The test-only knobs arrive
// as environment, not protocol: ENGINE_CHILD_MARKER (append one
// line per spawn), ENGINE_CHILD_PIDFILE (write the pid),
// ENGINE_CHILD_CRASH (exit before serving), ENGINE_CHILD_STDERR
// (print one line to stderr), ENGINE_CHILD_ARGV (record the
// supervisor's argv, before parsing).
func TestEngineChildProcess(t *testing.T) {
	if os.Getenv("ENGINE_CHILD") != "1" {
		t.Skip("child role: spawned by the spawn-mode tests in this file")
	}
	fs := flag.NewFlagSet("engine-child", flag.ExitOnError)
	modelPath := fs.String(
		"m",
		"",
		"weights path; the id is its basename minus .gguf",
	)
	port := fs.Int("port", 0, "listen port")
	parallel := fs.Int("parallel", 1, "slots")
	// The supervisor appends the RAM-only silencing flags (#23) to
	// every child's argv; the mock engine ignores them, but the
	// FlagSet must know them or parsing exits.
	fs.Bool(
		"log-disable",
		false,
		"llama-server's logging off switch; ignored by the mock",
	)
	if argvFile := os.Getenv("ENGINE_CHILD_ARGV"); argvFile != "" {
		_ = os.WriteFile(
			argvFile,
			[]byte(strings.Join(flag.Args(), "\n")),
			0o644,
		)
	}
	if err := fs.Parse(flag.Args()); err != nil {
		os.Exit(3)
	}
	if msg := os.Getenv("ENGINE_CHILD_STDERR"); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
	}
	if marker := os.Getenv("ENGINE_CHILD_MARKER"); marker != "" {
		f, err := os.OpenFile(
			marker,
			os.O_APPEND|os.O_CREATE|os.O_WRONLY,
			0o644,
		)
		if err == nil {
			fmt.Fprintln(f, "spawn")
			f.Close()
		}
	}
	if pidfile := os.Getenv("ENGINE_CHILD_PIDFILE"); pidfile != "" {
		_ = os.WriteFile(pidfile, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	if os.Getenv("ENGINE_CHILD_CRASH") == "1" {
		os.Exit(1)
	}
	id := strings.TrimSuffix(filepath.Base(*modelPath), ".gguf")
	e, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: id, Parallel: *parallel}},
		TokenDelay: time.Millisecond,
	})
	if err != nil {
		os.Exit(3)
	}
	h := e.Handler()
	// The pace file is the contention tests' live TTFT injection: a
	// duration re-read per request, so a running child's pace can be
	// collapsed and recovered from the parent test without a restart
	// (the real foreign load never restarts the engine either).
	if paceFile := os.Getenv("ENGINE_CHILD_PACE"); paceFile != "" {
		h = pacedHandler(paceFile, e, h)
	}
	if err := http.ListenAndServe(
		fmt.Sprintf("127.0.0.1:%d", *port),
		h,
	); err != nil {
		os.Exit(3)
	}
}

// pacedHandler re-reads the pace file before every request and
// applies it as the engine's token delay — the child-role half of
// the contention tests' injection.
func pacedHandler(
	paceFile string,
	e *mockengine.Engine,
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, err := os.ReadFile(paceFile); err == nil {
			if d, err := time.ParseDuration(strings.TrimSpace(string(b))); err == nil {
				e.SetTokenDelay(d)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// childCommand returns the supervisor Command that re-executes this
// test binary as the mock engine.
func childCommand() []string {
	return []string{os.Args[0], "-test.run=^TestEngineChildProcess$", "--"}
}

// freePort returns an unused 127.0.0.1 port. There is a small race
// between closing the listener and the child binding it; the
// supervisor's restart loop absorbs the rare collision.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// childModel writes a weights placeholder and returns its spec.
func childModel(t *testing.T, port int) engine.ModelSpec {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mock-8b-q4.gguf")
	if err := os.WriteFile(path, []byte("not really gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	return engine.ModelSpec{
		ID:       "mock-8b-q4",
		Path:     path,
		Port:     port,
		Parallel: 2,
	}
}

// spawnConfig builds a fast-timing spawn-mode config against the
// re-exec child.
func spawnConfig(model engine.ModelSpec) engine.Config {
	return engine.Config{
		Identity: "mock-engine b0",
		Command:  childCommand(),
		Models:   []engine.ModelSpec{model},
		GPUProbe: testProbe,
		Verifier: newStubVerifier(
			model.ID,
		), // the gate is required; the stub vouches for the test model
		HealthInterval:    15 * time.Millisecond,
		BenchInterval:     10 * time.Second,
		RestartMinBackoff: 10 * time.Millisecond,
		RestartMaxBackoff: 40 * time.Millisecond,
		RequestTimeout:    2 * time.Second,
	}
}

// alive reports whether the process pid is running.
func alive(pid int) bool {
	return syscall.Kill(pid, syscall.Signal(0)) == nil
}

// TestSpawnModeServesAndRecovers is the spawn-mode happy path: the
// supervisor starts the child, the probe and benchmark pass through
// its port, and a killed child is restarted and re-proven — the
// node returns to active on its own.
func TestSpawnModeServesAndRecovers(t *testing.T) {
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
	c := s.Capacity()
	if len(c.Models) != 1 || c.Models[0].SlotsFree != 2 {
		t.Errorf("models = %+v, want the child model with 2 slots", c.Models)
	}
	if rate := c.Bench["mock-8b-q4_tok_s"]; rate <= 0 {
		t.Error("no benchmark rate through the spawned child")
	}

	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("read pidfile: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if !alive(pid) {
		t.Fatalf("child pid %d is not running", pid)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	poll(
		t,
		"dead child observed",
		2*time.Second,
		func() bool { return !alive(pid) },
	)

	// The restart loop brings the engine back and the re-benchmark
	// re-proves it: active again without anyone touching the beadle.
	poll(
		t,
		"active again after the child is restarted",
		4*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	stop()
}

// TestSpawnModeNoOrphan pins the shutdown contract: cancelling Run
// kills the child — a beadle exit must not strand a llama-server on
// the member's box.
func TestSpawnModeNoOrphan(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	pidfile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("ENGINE_CHILD_PIDFILE", pidfile)

	model := childModel(t, freePort(t))
	s := engine.New(spawnConfig(model))
	stop := runSupervisor(t, s)
	poll(t, "active before shutdown", 3*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	stop()

	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("read pidfile: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	poll(t, "child gone after Run returns", 2*time.Second, func() bool {
		return !alive(pid)
	})
}

// TestSpawnModeCrashLoopBackoff pins the restart schedule against a
// child that exits immediately: restarts continue forever, on the
// compounding backoff — several attempts inside the window, and no
// hot loop. The dialer's retry test in dial_test.go is the same
// assertion applied to connections.
func TestSpawnModeCrashLoopBackoff(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	t.Setenv("ENGINE_CHILD_CRASH", "1")
	marker := filepath.Join(t.TempDir(), "marker")
	t.Setenv("ENGINE_CHILD_MARKER", marker)

	model := childModel(t, freePort(t))
	cfg := spawnConfig(model)
	cfg.RestartMinBackoff = 15 * time.Millisecond
	cfg.RestartMaxBackoff = 60 * time.Millisecond
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	time.Sleep(400 * time.Millisecond)
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	spawns := strings.Count(string(b), "spawn")
	// Compounding 15→30→60→60…ms: ~10 spawns in 400ms. A hot loop
	// gives 100+; a stalled loop gives 1.
	if spawns < 4 {
		t.Errorf("only %d spawns in 400ms — not restarting", spawns)
	}
	if spawns > 40 {
		t.Errorf(
			"%d spawns in 400ms — restarting faster than the schedule",
			spawns,
		)
	}
	if stateIs(s, protocol.NodeStateActive) {
		t.Error(
			"state = active with a crash-looping engine — never proven, never " +
				"advertised",
		)
	}
	stop()
}

// TestSpawnModeStderrForwarded pins the member's real clue: the
// child's stderr lines land in the supervisor's log, tagged with
// the model — the engine's own complaint is what to act on when
// the node flips unhealthy.
func TestSpawnModeStderrForwarded(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	t.Setenv("ENGINE_CHILD_STDERR", "engine failed to load weights")

	model := childModel(t, freePort(t))
	logBuf := &syncBuffer{}
	cfg := spawnConfig(model)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	poll(t, "active with the child serving", 3*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	if !strings.Contains(logBuf.String(), "engine failed to load weights") {
		t.Error("the child's stderr never reached the supervisor's log")
	}
	if !strings.Contains(logBuf.String(), "engine stderr") {
		t.Error("the forwarded line is not tagged as engine stderr")
	}
	stop()
}

// TestSpawnModeArgvCarriesSilencingFlags pins the RAM-only argv
// (#23): a spawned child's real command line carries --log-disable
// — the switch that keeps the engine's own logging, prompts
// included, off — and never --log-file, the switch that would
// point it at disk. The child helper records the argv it received
// before parsing it; the supervisor under test built that argv.
func TestSpawnModeArgvCarriesSilencingFlags(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	argvFile := filepath.Join(t.TempDir(), "argv")
	t.Setenv("ENGINE_CHILD_ARGV", argvFile)

	model := childModel(t, freePort(t))
	s := engine.New(spawnConfig(model))
	stop := runSupervisor(t, s)
	poll(t, "child spawned", 3*time.Second, func() bool {
		b, err := os.ReadFile(argvFile)
		return err == nil && strings.Contains(string(b), "-m")
	})
	stop()

	b, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read argv: %v", err)
	}
	argv := string(b)
	if !strings.Contains(argv, "--log-disable") {
		t.Errorf("child argv lacks --log-disable:\n%s", argv)
	}
	if strings.Contains(argv, "--log-file") {
		t.Errorf("child argv carries --log-file:\n%s", argv)
	}
}
