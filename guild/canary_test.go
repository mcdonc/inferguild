package main_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

const (
	canaryNodeID   = "n_canary"
	canaryToken    = "ntok_canary_secret"
	canaryModel    = "mock-8b-q4"
	canaryIdentity = "mock-canary b0"
)

// TestDaemonNeverHashesWeights pins #539's structural claim: the
// proposal lane carries declared facts, and no package under
// guild/ — the daemon's own packages — imports crypto/sha256, the
// import every hasher this tree once used needed. The scan is a
// tripwire against the hash-lane machinery's reintroduction, the
// same posture the canary's state-dir snapshot holds for writes;
// what it does not reach (a future os.ReadFile of weights, a
// hasher behind another import) is the deleted machinery's own
// absence, pinned by the exclusions list and the tests it left.
// guild/e2elane is exempt: it is the dev lane's own harness, whose
// fixture builder digests a model file for the fake hall it mints;
// it is never linked into the daemon.
func TestDaemonNeverHashesWeights(t *testing.T) {
	err := filepath.WalkDir(".", func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "e2elane" || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "crypto/sha256") {
			t.Errorf("%s imports crypto/sha256 — the daemon carries "+
				"declared facts and never hashes (#539)", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCanaryMarkersStayInRAM(t *testing.T) {
	promptMarker := marker(t, "prompt")
	completionMarker := marker(t, "completion")

	stateDir := t.TempDir()
	ident, err := creds.Open(filepath.Join(stateDir, "node.json"))
	if err != nil {
		t.Fatalf("open creds: %v", err)
	}
	if err := ident.Save(canaryNodeID, canaryToken); err != nil {
		t.Fatalf("store identity: %v", err)
	}
	engineCfg := fmt.Sprintf(
		`{"identity":%q,"url":"http://127.0.0.1:8099","parallel":2,`+
			`"models":[{"id":%q,"quant":"q4_0","context":8192}]}`,
		canaryIdentity,
		canaryModel,
	)
	if err := os.WriteFile(
		filepath.Join(stateDir, "engine.json"),
		[]byte(engineCfg),
		0o600,
	); err != nil {
		t.Fatalf("write engine config: %v", err)
	}
	before := treeSnapshot(t, stateDir)

	// The captured sinks: one logger shared by the daemon's three
	// components, and the process's standard streams pointed at
	// pipes — see swapStdStreams for the exact scope. The control
	// lines are the captures' positive control: if the plumbing
	// breaks silently, the absence assertions below would pass
	// vacuously — these must be present or the test fails loud.
	const stderrControl = "canary-capture-stderr-control"
	const stdoutControl = "canary-capture-stdout-control"
	var logs canaryBuffer
	daemonLog := slog.New(
		slog.NewTextHandler(
			&logs,
			&slog.HandlerOptions{Level: slog.LevelDebug},
		),
	)
	restoreStreams := swapStdStreams(t)
	fmt.Fprintln(os.Stderr, stderrControl)
	fmt.Println(stdoutControl)

	cl := newCatalogLoop(t)
	h := hub.New(
		hub.Config{
			Tokens:  map[string]string{canaryNodeID: canaryToken},
			Catalog: cl.Hub,
		},
	)

	r := relay.New(
		relay.Config{Hub: h, Billing: &relay.Billing{Catalog: cl.Rates}},
	)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	eng, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: canaryModel, Parallel: 2}},
		TokenDelay: time.Millisecond,
		Literal:    completionMarker,
	})
	if err != nil {
		t.Fatalf("mockengine: %v", err)
	}
	capture := &engineCapture{body: make(chan string, 8)}
	engineS := httptest.NewServer(capture.wrap(eng.Handler()))
	t.Cleanup(engineS.Close)

	sup := engine.New(engine.Config{
		Identity:       canaryIdentity,
		URL:            engineS.URL,
		Models:         []engine.ModelSpec{{ID: canaryModel}},
		GPUProbe:       gpu.OS,
		Verifier:       cl.Store,
		HealthInterval: 10 * time.Millisecond,
		BenchInterval:  time.Hour,
		Log:            daemonLog,
	})
	runner := jobs.New(jobs.Config{Resolve: sup.EngineURL, Log: daemonLog})
	d := dial.New(dial.Config{
		URL:         srv.URL + "/node",
		Credentials: ident,
		Daemon: protocol.DaemonReport{
			Name:    "daemon",
			Version: "canary",
			Engine:  canaryIdentity,
			OS:      "linux",
		},
		Capacity:   sup.Capacity,
		Jobs:       runner.Run,
		Catalog:    cl.Store.SetCatalog,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
		Jitter:     identity(),
		Heartbeat:  25 * time.Millisecond,
		Log:        daemonLog,
	})
	go func() {
		for range sup.Changes() {
			d.Notify()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan error, 1)
	engDone := make(chan error, 1)
	go func() { dialDone <- d.Run(ctx) }()
	go func() { engDone <- sup.Run(ctx) }()
	waitActive(t, h, canaryNodeID)

	resp, err := http.Post(
		srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(
			chatBodyE2E("please answer about "+promptMarker, true),
		),
	)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var reply strings.Builder
	for _, p := range ssePayloads(t, resp) {
		if p == "[DONE]" {
			continue
		}
		c, _ := decodeChoice(t, p)
		reply.WriteString(c)
	}

	// Positive controls first — content flows where it should. The
	// completion marker reaches the client; the prompt marker
	// reached the engine (scan the capture the e2e way: the startup
	// benchmark's request is in the channel too).
	if !strings.Contains(reply.String(), completionMarker) {
		t.Errorf(
			"the completion marker never reached the client: %q",
			reply.String(),
		)
	}
	sawPrompt := false
	deadline := time.After(2 * time.Second)
	for !sawPrompt {
		for i := len(capture.body); i > 0; i-- {
			if strings.Contains(<-capture.body, promptMarker) {
				sawPrompt = true
			}
		}
		if sawPrompt {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the prompt marker never reached the engine")
		case <-time.After(10 * time.Millisecond):
		}
	}

	cancel()
	for _, ch := range []<-chan error{dialDone, engDone} {
		select {
		case err := <-ch:
			// The wait asserts the stop, not the exit error.
			_ = err
		case <-time.After(2 * time.Second):
			t.Errorf("component did not stop")
		}
	}
	stderr, stdout := restoreStreams()
	after := treeSnapshot(t, stateDir)

	// The captures' positive control: the plumbing is alive.
	if !strings.Contains(stderr, stderrControl) {
		t.Error(
			"the stderr capture is broken (positive control missing) — the absence " +
				"assertions were vacuous",
		)
	}
	if !strings.Contains(stdout, stdoutControl) {
		t.Error(
			"the stdout capture is broken (positive control missing) — the absence " +
				"assertions were vacuous",
		)
	}

	for name, got := range map[string]string{
		"daemon log": logs.String(),
		"stderr":     stderr,
		"stdout":     stdout,
	} {
		for _, secret := range []string{promptMarker, completionMarker, canaryToken} {
			if strings.Contains(got, secret) {
				t.Errorf("%s carries %q", name, secret)
			}
		}
	}
	if len(before) != len(after) {
		t.Errorf(
			"state dir file count %d → %d; a file was created or removed under it",
			len(before),
			len(after),
		)
	}
	for rel, fp := range after {
		if before[rel] != fp {
			t.Errorf(
				"state file %q changed: was %s, now %s",
				rel,
				before[rel],
				fp,
			)
		}
	}
}

// marker builds one unique canary string. Random, so a stale leak
// from an earlier run can never satisfy this one.
func marker(t *testing.T, kind string) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("marker: %v", err)
	}
	return "canary-" + kind + "-" + hex.EncodeToString(b[:])
}

type canaryBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *canaryBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *canaryBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// swapStdStreams points the process's standard streams at pipes
// and returns the restore function; restore returns what each
// captured. The capture is everything a node component can reach
// without opening a file: the os.Stderr and os.Stdout variables
// (fmt.Fprintf, fmt.Println), the log package's default writer, and
// slog's default logger — the last two bind their output at package
// init, so the variable swap alone would miss them. What stays
// outside: the runtime's own fd 2 output (a panic), which bypasses
// the variables and the daemon's code paths alike — outside what
// this discipline claims. Restore is idempotent and registered as a
// t.Cleanup: a t.Fatal mid-test must not leave the streams pointed
// at dead pipes for the rest of the package.
func swapStdStreams(t *testing.T) (restore func() (stderr, stdout string)) {
	t.Helper()
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	oldErr, oldOut := os.Stderr, os.Stdout
	oldLog, oldSlog := log.Writer(), slog.Default()
	os.Stderr, os.Stdout = wErr, wOut
	log.SetOutput(wErr)
	var capErr, capOut canaryBuffer
	slog.SetDefault(
		slog.New(slog.NewTextHandler(&capWriter{buf: &capErr}, nil)),
	)
	doneErr, doneOut := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = io.Copy(&capErr, rErr)
		close(doneErr)
	}()
	go func() {
		_, _ = io.Copy(&capOut, rOut)
		close(doneOut)
	}()
	var once sync.Once
	var stderrText, stdoutText string
	restore = func() (string, string) {
		once.Do(func() {
			os.Stderr, os.Stdout = oldErr, oldOut
			log.SetOutput(oldLog)
			slog.SetDefault(oldSlog)
			_ = wErr.Close()
			_ = wOut.Close()
			<-doneErr
			<-doneOut
			_ = rErr.Close()
			_ = rOut.Close()
			stderrText, stdoutText = capErr.String(), capOut.String()
		})
		return stderrText, stdoutText
	}
	t.Cleanup(func() { _, _ = restore() })
	return restore
}

type capWriter struct{ buf *canaryBuffer }

func (w capWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func treeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(
		root,
		func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			out[rel] = fmt.Sprintf("size=%d mtime=%d sha256=%s",
				len(b), info.ModTime().UnixNano(), hex.EncodeToString(sum[:]))
			return nil
		},
	)
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}
